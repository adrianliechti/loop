package run

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strconv"
	"time"

	"github.com/adrianliechti/go-cli"
	"github.com/adrianliechti/loop/internal/pod"
	"github.com/adrianliechti/loop/pkg/docker"
	"github.com/adrianliechti/loop/pkg/kubernetes"
	"github.com/adrianliechti/loop/pkg/remotemount"
	"github.com/adrianliechti/loop/pkg/ssh"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/rand"
)

const (
	mainContainer   = "main"
	tunnelContainer = "loop-tunnel"

	// readyFile exists in the tunnel container once all is set up.
	readyFile = "/tmp/loop-ready"
)

type Container struct {
	Image string

	// Args replace the default command of the image, like in "docker run".
	Args []string

	Identity *Identity

	TTY bool

	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer

	Ports   []Port
	Volumes []Volume
}

type Identity struct {
	UID int
	GID int
}

type Port struct {
	Source int
	Target int
}

type Volume struct {
	Source string
	Target string

	Identity *Identity
}

type SyncMode string

const (
	SyncModeNone  SyncMode = ""
	SyncModeMount SyncMode = "mount"
)

type RunOptions struct {
	Name      string
	Namespace string

	// Loop Tunnel image overwrite
	Image string

	SyncMode SyncMode

	OnCreate func(ctx context.Context, client kubernetes.Client, pod *corev1.Pod) error
	OnReady  func(ctx context.Context, client kubernetes.Client, pod *corev1.Pod) error
	OnDelete func(ctx context.Context, client kubernetes.Client, pod *corev1.Pod) error
}

// ExitError reports that the container ran, but ended with a failure.
type ExitError struct {
	Code int
}

func (e *ExitError) Error() string {
	return fmt.Sprintf("container exited with code %d", e.Code)
}

// Run creates a container and attaches to it until it exits. If it fails, the
// error is an *ExitError.
func Run(ctx context.Context, client kubernetes.Client, container *Container, options *RunOptions) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	if options == nil {
		options = new(RunOptions)
	}

	if options.Name == "" {
		options.Name = "loop-run-" + rand.String(7)
	}

	if options.Namespace == "" {
		options.Namespace = client.Namespace()
	}

	if options.Image == "" {
		options.Image = pod.TunnelImage
	}

	// Find out about mistakes before there is a pod.
	if err := checkVolumes(container.Volumes); err != nil {
		return err
	}

	listeners, err := listen(container.Ports)

	if err != nil {
		return err
	}

	defer closeAll(listeners)

	p := templatePod(container, options)

	if options.OnCreate != nil {
		if err := options.OnCreate(ctx, client, p); err != nil {
			return err
		}
	}

	if options.OnDelete != nil {
		defer func() {
			ctx, cancel := pod.CleanupContext(ctx)
			defer cancel()

			if err := options.OnDelete(ctx, client, p); err != nil {
				cli.Warnf("★ Cleanup failed: %v", err)
			}
		}()
	}

	// Status goes to stderr: stdout belongs to the container.
	cli.Debugf("★ Creating container (%s/%s)...", p.Namespace, p.Name)

	if err := pod.Create(ctx, client, p); err != nil {
		return err
	}

	defer func() {
		cli.Debugf("★ Removing container (%s/%s)...", p.Namespace, p.Name)

		ctx, cancel := pod.CleanupContext(ctx)
		defer cancel()

		if err := pod.Delete(ctx, client, p.Namespace, p.Name); err != nil {
			cli.Warnf("★ Could not remove container (%s/%s): %v", p.Namespace, p.Name, err)
		}
	}()

	if len(p.Spec.InitContainers) > 0 {
		close, err := connectTunnel(ctx, cancel, client, p, container, options, listeners)

		if err != nil {
			return err
		}

		defer close()
	}

	started, err := client.WaitForContainer(ctx, p.Namespace, p.Name, mainContainer)

	if err != nil {
		return err
	}

	if options.OnReady != nil {
		if err := options.OnReady(ctx, client, p); err != nil {
			return err
		}
	}

	return attach(ctx, client, started, container)
}

func checkVolumes(volumes []Volume) error {
	for _, v := range volumes {
		info, err := os.Stat(v.Source)

		if err != nil {
			return fmt.Errorf("invalid volume source: %w", err)
		}

		if !info.IsDir() {
			return fmt.Errorf("invalid volume source: %s is not a directory", v.Source)
		}
	}

	return nil
}

func listen(ports []Port) ([]net.Listener, error) {
	var listeners []net.Listener

	for _, p := range ports {
		l, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(p.Source)))

		if err != nil {
			closeAll(listeners)
			return nil, err
		}

		listeners = append(listeners, l)
	}

	return listeners, nil
}

func closeAll(listeners []net.Listener) {
	for _, l := range listeners {
		l.Close()
	}
}

// attach connects the local streams to the main container and returns its exit
// status.
func attach(ctx context.Context, client kubernetes.Client, p *corev1.Pod, container *Container) error {
	out := &countingWriter{w: container.Stdout}

	// Whatever the container has printed so far is not replayed on attach. The
	// log does not tell errors from other output, as with "kubectl run".
	printLogs(ctx, client, p, out)

	if terminated(p) != nil {
		return exitStatus(ctx, client, p)
	}

	logged := out.n
	err := client.PodAttach(ctx, p.Namespace, p.Name, mainContainer, container.TTY, container.Stdin, stdout(out), container.Stderr)

	if ctx.Err() != nil {
		return context.Cause(ctx)
	}

	status := exitStatus(ctx, client, p)

	// It may also end right before we attach, which then either fails or has
	// nothing to offer. The log is complete by now, so get the rest from there.
	if _, exited := errors.AsType[*ExitError](status); (status == nil || exited) && out.n == logged {
		printLogs(ctx, client, p, &countingWriter{w: container.Stdout, skip: logged})
		return status
	}

	return cmp.Or(err, status)
}

func printLogs(ctx context.Context, client kubernetes.Client, p *corev1.Pod, out *countingWriter) {
	if out.w == nil {
		return
	}

	// Best effort: there is no log yet if the container has only just started.
	client.PodLogs(ctx, p.Namespace, p.Name, mainContainer, false, out)
}

// exitStatus returns an error if the main container has failed, waiting a
// moment for the cluster to take note of its end.
func exitStatus(ctx context.Context, client kubernetes.Client, p *corev1.Pod) error {
	ctx, cancel := context.WithTimeoutCause(ctx, 10*time.Second, errors.New("container did not report an exit code"))
	defer cancel()

	for {
		if state := terminated(p); state != nil {
			if state.ExitCode != 0 {
				return &ExitError{Code: int(state.ExitCode)}
			}

			return nil
		}

		select {
		case <-time.After(200 * time.Millisecond):
		case <-ctx.Done():
			return context.Cause(ctx)
		}

		current, err := client.CoreV1().Pods(p.Namespace).Get(ctx, p.Name, metav1.GetOptions{})

		if err != nil {
			return err
		}

		p = current
	}
}

func terminated(p *corev1.Pod) *corev1.ContainerStateTerminated {
	return kubernetes.ContainerState(*p, mainContainer).Terminated
}

// stdout keeps a missing writer nil, which tells the server not to send any.
func stdout(out *countingWriter) io.Writer {
	if out.w == nil {
		return nil
	}

	return out
}

// countingWriter counts what passes through, after dropping the first skip bytes.
type countingWriter struct {
	w    io.Writer
	n    int64
	skip int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	size := len(p)
	c.n += int64(size)

	drop := min(c.skip, int64(size))
	c.skip -= drop

	if _, err := c.w.Write(p[drop:]); err != nil {
		return 0, err
	}

	return size, nil
}

func templatePod(container *Container, options *RunOptions) *corev1.Pod {
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      options.Name,
			Namespace: options.Namespace,
		},

		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name: mainContainer,

					Image:           container.Image,
					ImagePullPolicy: corev1.PullAlways,

					Args: container.Args,

					// Once, so that the container sees the end of the input.
					TTY:       container.TTY,
					Stdin:     container.Stdin != nil,
					StdinOnce: container.Stdin != nil,
				},
			},

			RestartPolicy: corev1.RestartPolicyNever,

			TerminationGracePeriodSeconds: new(int64(10)),
		},
	}

	if len(container.Volumes) == 0 && len(container.Ports) == 0 {
		return p
	}

	// The tunnel is a sidecar, so that the main container does not start before
	// its ports and volumes are available.
	tunnel := corev1.Container{
		Name: tunnelContainer,

		Image:           options.Image,
		ImagePullPolicy: corev1.PullAlways,

		RestartPolicy: new(corev1.ContainerRestartPolicyAlways),

		StartupProbe: &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				Exec: &corev1.ExecAction{
					Command: []string{"test", "-f", readyFile},
				},
			},

			PeriodSeconds:    1,
			FailureThreshold: 300,
		},

		SecurityContext: &corev1.SecurityContext{},

		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("50m"),
				corev1.ResourceMemory: resource.MustParse("64Mi"),
			},

			Limits: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("200m"),
				corev1.ResourceMemory: resource.MustParse("128Mi"),
			},
		},
	}

	mounted := options.SyncMode == SyncModeMount

	// Each has a volume of its own, since a mount below a shared one would only
	// be visible to the main container through a subpath, which the node fails
	// to clean up.
	for i, v := range container.Volumes {
		name := volumeName(i)

		p.Spec.Volumes = append(p.Spec.Volumes, corev1.Volume{
			Name: name,

			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{},
			},
		})

		source := corev1.VolumeMount{Name: name, MountPath: volumePath(i)}
		target := corev1.VolumeMount{Name: name, MountPath: v.Target}

		if mounted {
			source.MountPropagation = new(corev1.MountPropagationBidirectional)
			target.MountPropagation = new(corev1.MountPropagationHostToContainer)
		}

		tunnel.VolumeMounts = append(tunnel.VolumeMounts, source)
		p.Spec.Containers[0].VolumeMounts = append(p.Spec.Containers[0].VolumeMounts, target)
	}

	if mounted && len(container.Volumes) > 0 {
		tunnel.SecurityContext.Privileged = new(true)

		// The cluster stops the tunnel as soon as the main container has ended,
		// which is before we could unmount anything.
		tunnel.Lifecycle = &corev1.Lifecycle{
			PreStop: &corev1.LifecycleHandler{
				Exec: &corev1.ExecAction{
					Command: remotemount.UnmountCommand,
				},
			},
		}
	} else {
		p.Spec.SecurityContext = &corev1.PodSecurityContext{
			Sysctls: []corev1.Sysctl{
				{Name: "net.ipv4.ip_unprivileged_port_start", Value: "22"},
			},
		}
	}

	p.Spec.InitContainers = []corev1.Container{tunnel}

	return p
}

func volumeName(index int) string {
	return fmt.Sprintf("loop-data-%d", index)
}

// volumePath is where a volume is found in the tunnel container.
func volumePath(index int) string {
	return fmt.Sprintf("/data/%d", index)
}

// connectTunnel sets up the ports and volumes and lets the main container start
// then. They stay available until the returned function is called. If they fail
// before that, it calls cancel.
func connectTunnel(ctx context.Context, cancel context.CancelCauseFunc, client kubernetes.Client, p *corev1.Pod, container *Container, options *RunOptions, listeners []net.Listener) (func(), error) {
	// Older versions ignore the unknown field and would wait for it to end.
	if p.Spec.InitContainers[0].RestartPolicy == nil {
		return nil, errors.New("ports and volumes require Kubernetes 1.29 or later")
	}

	if _, err := client.WaitForContainer(ctx, p.Namespace, p.Name, tunnelContainer); err != nil {
		return nil, err
	}

	conn, err := pod.ConnectSSH(ctx, cancel, client, p.Namespace, p.Name)

	if err != nil {
		return nil, err
	}

	var mounts []*remotemount.Mount

	closeTunnel := func() {
		for _, m := range slices.Backward(mounts) {
			if err := m.Close(); err != nil {
				cli.Warnf("★ Could not unmount volume: %v", err)
			}
		}

		conn.Close()
	}

	for i, port := range container.Ports {
		go conn.Forward(listeners[i], net.JoinHostPort("127.0.0.1", strconv.Itoa(port.Target)))
	}

	for i, v := range container.Volumes {
		if options.SyncMode != SyncModeMount {
			if err := copyVolume(ctx, conn, v, volumePath(i)); err != nil {
				closeTunnel()
				return nil, err
			}

			continue
		}

		mount, err := remotemount.NewMount(ctx, conn, v.Source, volumePath(i))

		if err != nil {
			closeTunnel()
			return nil, err
		}

		mounts = append(mounts, mount)
	}

	if err := conn.Run(ctx, "touch "+readyFile, nil, nil, nil); err != nil {
		closeTunnel()
		return nil, err
	}

	return closeTunnel, nil
}

func copyVolume(ctx context.Context, conn *ssh.Client, v Volume, target string) error {
	options := &docker.TarballOptions{}

	if v.Identity != nil {
		options.UID = &v.Identity.UID
		options.GID = &v.Identity.GID
	}

	r, w := io.Pipe()

	// Releases the writer if nobody reads anymore.
	defer r.Close()

	go func() {
		w.CloseWithError(docker.WriteTarball(w, v.Source, options))
	}()

	var stderr bytes.Buffer

	if err := conn.Run(ctx, "tar xf - -C "+target, r, nil, &stderr); err != nil {
		return fmt.Errorf("could not copy %s: %w: %s", v.Source, err, bytes.TrimSpace(stderr.Bytes()))
	}

	return nil
}
