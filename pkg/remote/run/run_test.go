package run

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/adrianliechti/loop/internal/kubetest"
	"github.com/adrianliechti/loop/internal/sshtest"
	"github.com/adrianliechti/loop/pkg/kubernetes"
	"github.com/adrianliechti/loop/pkg/remotemount"

	corev1 "k8s.io/api/core/v1"
)

func running(pod *corev1.Pod) error {
	pod.Status.Phase = corev1.PodRunning
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: mainContainer, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}

	return nil
}

func exited(code int32) func(pod *corev1.Pod) error {
	return func(pod *corev1.Pod) error {
		pod.Status.Phase = corev1.PodSucceeded
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: mainContainer, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: code}}}}

		return nil
	}
}

// containerOf returns a client for a container that has printed before by the
// time somebody attaches, and after from then on.
func containerOf(t *testing.T, before, after string, code int32) *kubetest.Client {
	t.Helper()

	client := kubetest.New()
	client.Start = running

	printed := before

	client.Logs = func(_ string, stdout io.Writer) error {
		_, err := io.WriteString(stdout, printed)
		return err
	}

	client.Attach = func(_ string, _ bool, _ io.Reader, stdout, _ io.Writer) error {
		printed += after

		if stdout != nil {
			io.WriteString(stdout, after)
		}

		finish(t, client, code)

		return nil
	}

	return client
}

// finish ends the container of the only pod.
func finish(t *testing.T, client *kubetest.Client, code int32) {
	t.Helper()

	client.Start = exited(code)

	if _, err := client.WaitForPod(context.Background(), "mine", client.PodNames()[0]); err != nil {
		t.Error(err)
	}
}

func TestRunOutput(t *testing.T) {
	for name, tt := range map[string]struct {
		before, after string

		want string
	}{
		"all before attaching": {"a\nb\n", "", "a\nb\n"},
		"all while attached":   {"", "a\nb\n", "a\nb\n"},
		"some of both":         {"a\n", "b\n", "a\nb\n"},
		"nothing":              {"", "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			client := containerOf(t, tt.before, tt.after, 0)

			var stdout bytes.Buffer

			if err := Run(t.Context(), client, &Container{Image: "alpine", Stdout: &stdout}, nil); err != nil {
				t.Fatal(err)
			}

			if got := stdout.String(); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}

			if got := client.PodNames(); len(got) != 0 {
				t.Errorf("%v was left behind", got)
			}
		})
	}
}

// The container may end between reading the log and attaching to it. Attaching
// does not return the rest then, or fails.
func TestRunEndsWhileAttaching(t *testing.T) {
	for name, attachErr := range map[string]error{"no output": nil, "error": errors.New("container not running")} {
		t.Run(name, func(t *testing.T) {
			client := kubetest.New()
			client.Start = running

			log := "a\n"

			client.Logs = func(_ string, stdout io.Writer) error {
				_, err := io.WriteString(stdout, log)
				return err
			}

			client.Attach = func(string, bool, io.Reader, io.Writer, io.Writer) error {
				log += "b\n"
				finish(t, client, 2)

				return attachErr
			}

			var stdout bytes.Buffer

			err := Run(t.Context(), client, &Container{Image: "alpine", Stdout: &stdout}, nil)

			if exit, ok := errors.AsType[*ExitError](err); !ok || exit.Code != 2 {
				t.Errorf("got %v, want exit code 2", err)
			}

			if got := stdout.String(); got != "a\nb\n" {
				t.Errorf("got %q", got)
			}
		})
	}
}

func TestRunShortLived(t *testing.T) {
	client := kubetest.New()
	client.Start = exited(7)

	client.Logs = func(_ string, stdout io.Writer) error {
		_, err := io.WriteString(stdout, "done")
		return err
	}

	var stdout bytes.Buffer

	err := Run(t.Context(), client, &Container{Image: "alpine", Stdout: &stdout}, nil)

	if exit, ok := errors.AsType[*ExitError](err); !ok || exit.Code != 7 || stdout.String() != "done" {
		t.Errorf("got %v and %q", err, &stdout)
	}
}

func TestRunInterrupted(t *testing.T) {
	client := containerOf(t, "", "", 0)

	ctx, cancel := context.WithCancel(t.Context())

	client.Attach = func(string, bool, io.Reader, io.Writer, io.Writer) error {
		cancel()
		return errors.New("use of closed network connection")
	}

	if err := Run(ctx, client, &Container{Image: "alpine", Stdout: io.Discard}, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}

	if got := client.PodNames(); len(got) != 0 {
		t.Errorf("%v was left behind", got)
	}
}

func TestRunHooks(t *testing.T) {
	client := containerOf(t, "", "", 0)

	var calls []string

	hook := func(name string) func(context.Context, kubernetes.Client, *corev1.Pod) error {
		return func(ctx context.Context, _ kubernetes.Client, pod *corev1.Pod) error {
			calls = append(calls, name+" "+pod.Name)
			return ctx.Err()
		}
	}

	options := &RunOptions{Name: "a", OnCreate: hook("create"), OnReady: hook("ready"), OnDelete: hook("delete")}

	if err := Run(t.Context(), client, &Container{Image: "alpine"}, options); err != nil {
		t.Fatal(err)
	}

	if want := []string{"create a", "ready a", "delete a"}; !slices.Equal(calls, want) {
		t.Errorf("got %v, want %v", calls, want)
	}

	// A failed hook prevents that anything is created.
	failure := errors.New("no")
	options.OnCreate = func(context.Context, kubernetes.Client, *corev1.Pod) error { return failure }

	if err := Run(t.Context(), client, &Container{Image: "alpine"}, options); !errors.Is(err, failure) || len(client.PodNames()) != 0 {
		t.Errorf("got %v and %v", err, client.PodNames())
	}
}

// Mistakes have to be reported before there is a pod.
func TestRunInvalid(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")

	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	l, err := net.Listen("tcp", "127.0.0.1:0")

	if err != nil {
		t.Fatal(err)
	}

	defer l.Close()

	for name, container := range map[string]*Container{
		"missing directory": {Volumes: []Volume{{Source: filepath.Join(dir, "missing"), Target: "/x"}}},
		"file":              {Volumes: []Volume{{Source: file, Target: "/x"}}},
		"port in use":       {Ports: []Port{{Source: l.Addr().(*net.TCPAddr).Port, Target: 80}}},
	} {
		client := kubetest.New()

		client.Start = func(*corev1.Pod) error {
			t.Errorf("%s: a pod was created", name)
			return errors.New("unexpected")
		}

		if err := Run(t.Context(), client, container, nil); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestTemplatePod(t *testing.T) {
	// Without ports and volumes, there is no need for a tunnel, nor for any
	// privileges or a particular version of Kubernetes.
	p := templatePod(&Container{Image: "alpine", Args: []string{"sh", "-c", "true"}}, &RunOptions{Name: "a", Namespace: "mine"})

	if len(p.Spec.InitContainers) != 0 || len(p.Spec.Containers) != 1 || p.Spec.SecurityContext != nil || p.Spec.Containers[0].SecurityContext != nil {
		t.Errorf("got %+v", p.Spec)
	}

	main := p.Spec.Containers[0]

	// The entrypoint of the image still applies, like in "docker run".
	if main.Command != nil || !slices.Equal(main.Args, []string{"sh", "-c", "true"}) || main.Stdin || main.StdinOnce {
		t.Errorf("got %+v", main)
	}

	p = templatePod(&Container{Stdin: strings.NewReader(""), TTY: true}, &RunOptions{})

	if main := p.Spec.Containers[0]; !main.Stdin || !main.StdinOnce || !main.TTY {
		t.Errorf("got %+v", main)
	}
}

func TestTemplatePodTunnel(t *testing.T) {
	volumes := []Volume{{Source: "/a", Target: "/app"}, {Source: "/b", Target: "/app/node_modules"}}

	for _, mode := range []SyncMode{SyncModeMount, SyncModeNone} {
		p := templatePod(&Container{Volumes: volumes}, &RunOptions{SyncMode: mode})

		if len(p.Spec.InitContainers) != 1 || len(p.Spec.Volumes) != 2 {
			t.Fatalf("got %+v", p.Spec)
		}

		tunnel, main := p.Spec.InitContainers[0], p.Spec.Containers[0]

		// What makes the main container wait for its volumes
		if tunnel.RestartPolicy == nil || *tunnel.RestartPolicy != corev1.ContainerRestartPolicyAlways || tunnel.StartupProbe == nil {
			t.Error("the tunnel is not a sidecar")
		}

		for i, v := range volumes {
			a, b := tunnel.VolumeMounts[i], main.VolumeMounts[i]

			if a.Name != b.Name || a.MountPath != volumePath(i) || b.MountPath != v.Target {
				t.Errorf("volume %d: got %+v and %+v", i, a, b)
			}

			if mounted := mode == SyncModeMount; (a.MountPropagation != nil) != mounted || (b.MountPropagation != nil) != mounted {
				t.Errorf("volume %d: wrong mount propagation: %+v and %+v", i, a, b)
			}
		}

		// Only mounting requires it.
		privileged := tunnel.SecurityContext.Privileged != nil

		if privileged != (mode == SyncModeMount) || (tunnel.Lifecycle != nil) != privileged || main.SecurityContext != nil {
			t.Errorf("mode %q: privileged is %v", mode, privileged)
		}
	}

	p := templatePod(&Container{Ports: []Port{{80, 80}}}, &RunOptions{SyncMode: SyncModeMount})

	if len(p.Spec.InitContainers) != 1 || p.Spec.InitContainers[0].SecurityContext.Privileged != nil {
		t.Error("forwarding ports requires no privileges")
	}
}

// server runs the commands that the tunnel container gets.
type server struct {
	mu       sync.Mutex
	commands []string

	// files has the content of what was copied, by volume and name.
	files map[string]string
}

func (s *server) exec(command string, stdin io.Reader, _, stderr io.Writer) uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.commands = append(s.commands, command)

	if target, ok := strings.CutPrefix(command, "tar xf - -C "); ok {
		for r := tar.NewReader(stdin); ; {
			hdr, err := r.Next()

			if err != nil {
				return 0
			}

			data, _ := io.ReadAll(r)
			s.files[target+"/"+hdr.Name] = string(data)
		}
	}

	return 0
}

func TestRunWithTunnel(t *testing.T) {
	dir := t.TempDir()

	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	// What the container listens on
	target, err := net.Listen("tcp", "127.0.0.1:0")

	if err != nil {
		t.Fatal(err)
	}

	defer target.Close()

	go func() {
		conn, err := target.Accept()

		if err == nil {
			io.WriteString(conn, "hi")
			conn.Close()
		}
	}()

	local, err := net.Listen("tcp", "127.0.0.1:0")

	if err != nil {
		t.Fatal(err)
	}

	local.Close()

	s := &server{files: make(map[string]string)}

	client := containerOf(t, "", "", 0)
	client.Dial = func(string, int) (net.Conn, error) { return sshtest.Start(t, s.exec), nil }

	attach := client.Attach

	client.Attach = func(container string, tty bool, stdin io.Reader, stdout, stderr io.Writer) error {
		if s.files["/data/0/a.txt"] != "hello" {
			t.Errorf("container started without its files: %v", s.files)
		}

		if last := s.commands[len(s.commands)-1]; last != "touch "+readyFile {
			t.Errorf("container was released before the last command: %v", s.commands)
		}

		conn, err := net.DialTimeout("tcp", local.Addr().String(), 5*time.Second)

		if err != nil {
			t.Error(err)
		} else if got, _ := io.ReadAll(conn); string(got) != "hi" {
			t.Errorf("got %q from the port", got)
		}

		return attach(container, tty, stdin, stdout, stderr)
	}

	container := &Container{
		Ports:   []Port{{Source: local.Addr().(*net.TCPAddr).Port, Target: target.Addr().(*net.TCPAddr).Port}},
		Volumes: []Volume{{Source: dir, Target: "/app"}},
	}

	if err := Run(t.Context(), client, container, nil); err != nil {
		t.Fatal(err)
	}

	if got := client.PodNames(); len(got) != 0 {
		t.Errorf("%v was left behind", got)
	}
}

// Kubernetes drops fields that it does not know.
func TestRunWithTunnelOnOldCluster(t *testing.T) {
	client := containerOf(t, "", "", 0)

	container := &Container{Volumes: []Volume{{Source: t.TempDir(), Target: "/app"}}}

	drop := func(_ context.Context, _ kubernetes.Client, p *corev1.Pod) error {
		p.Spec.InitContainers[0].RestartPolicy = nil
		return nil
	}

	if err := Run(t.Context(), client, container, &RunOptions{OnCreate: drop}); err == nil || !strings.Contains(err.Error(), "1.29") {
		t.Errorf("got %v", err)
	}

	if got := client.PodNames(); len(got) != 0 {
		t.Errorf("%v was left behind", got)
	}
}

func TestUnmountCommand(t *testing.T) {
	if got := strings.Join(remotemount.UnmountCommand, " "); !strings.Contains(got, "fuse.sshfs") {
		t.Errorf("%q would unmount more than our own", got)
	}
}
