//go:build integration

// Package test runs the program against a real cluster.
//
// It takes the cluster from the kubeconfig and works in a namespace of its own,
// except for some pods and daemons that need privileges. Any cluster will do,
// such as one created by kind:
//
//	kind create cluster
//	go test -tags integration ./test
//
// The tests for "docker" require the Docker client, and those for "connect" to
// be root. They are skipped otherwise.
package test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/adrianliechti/loop/pkg/kubernetes"
	"github.com/adrianliechti/loop/pkg/system"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/rand"
)

const (
	alpineImage   = "public.ecr.aws/docker/library/alpine:3.20"
	nginxImage    = "public.ecr.aws/nginx/nginx:stable-alpine"
	registryImage = "public.ecr.aws/docker/library/registry:2"
)

var (
	// program is the path of the binary under test.
	program string

	client    kubernetes.Client
	namespace string
)

func TestMain(m *testing.M) {
	code, err := setup(m)

	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		code = 1
	}

	os.Exit(code)
}

func setup(m *testing.M) (int, error) {
	dir, err := os.MkdirTemp("", "loop")

	if err != nil {
		return 0, err
	}

	defer os.RemoveAll(dir)

	program = filepath.Join(dir, "loop")

	if runtime.GOOS == "windows" {
		program += ".exe"
	}

	if out, err := exec.Command("go", "build", "-o", program, "..").CombinedOutput(); err != nil {
		return 0, fmt.Errorf("%w: %s", err, out)
	}

	client, err = kubernetes.New()

	if err != nil {
		return 0, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	namespace = "loop-test-" + rand.String(5)

	if _, err := client.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}, metav1.CreateOptions{}); err != nil {
		return 0, err
	}

	defer client.CoreV1().Namespaces().Delete(context.Background(), namespace, metav1.DeleteOptions{})

	if err := client.Apply(ctx, namespace, strings.NewReader(fixtures)); err != nil {
		return 0, err
	}

	for _, name := range []string{"web-0", "web-1", "registry-0"} {
		if _, err := client.WaitForPod(ctx, namespace, name); err != nil {
			return 0, err
		}
	}

	return m.Run(), nil
}

// The port of the web server has a name, which the program has to look up. The
// registry only lets in "user" with the password "secret".
const fixtures = `
apiVersion: v1
kind: Service
metadata: {name: web}
spec:
  selector: {app: web}
  ports: [{port: 8080, targetPort: http}]
---
apiVersion: v1
kind: Service
metadata: {name: nodes}
spec:
  clusterIP: None
  selector: {app: web}
  ports: [{port: 80}]
---
apiVersion: apps/v1
kind: StatefulSet
metadata: {name: web}
spec:
  serviceName: nodes
  replicas: 2
  podManagementPolicy: Parallel
  selector: {matchLabels: {app: web}}
  template:
    metadata: {labels: {app: web}}
    spec:
      terminationGracePeriodSeconds: 2
      containers:
      - name: nginx
        image: ` + nginxImage + `
        ports: [{name: http, containerPort: 80}]
        readinessProbe: {httpGet: {path: /, port: http}, periodSeconds: 1}
---
apiVersion: v1
kind: ConfigMap
metadata: {name: registry}
data:
  htpasswd: "user:$2a$05$hikznqllplt1vMh96xOL0eT6IqHf4cvVsAELFozD2qaQNTRhs6Ch6"
---
apiVersion: v1
kind: Service
metadata: {name: registry}
spec:
  selector: {app: registry}
  ports: [{port: 5000}]
---
apiVersion: apps/v1
kind: StatefulSet
metadata: {name: registry}
spec:
  serviceName: registry
  selector: {matchLabels: {app: registry}}
  template:
    metadata: {labels: {app: registry}}
    spec:
      terminationGracePeriodSeconds: 2
      containers:
      - name: registry
        image: ` + registryImage + `
        env:
        - {name: REGISTRY_AUTH, value: htpasswd}
        - {name: REGISTRY_AUTH_HTPASSWD_REALM, value: test}
        - {name: REGISTRY_AUTH_HTPASSWD_PATH, value: /auth/htpasswd}
        volumeMounts: [{name: auth, mountPath: /auth}]
        readinessProbe: {tcpSocket: {port: 5000}, periodSeconds: 1}
      volumes: [{name: auth, configMap: {name: registry}}]
`

// loop is a running instance of the program.
type loop struct {
	*exec.Cmd

	t *testing.T

	stdout syncBuffer
	stderr syncBuffer

	done chan struct{}
	err  error
}

// syncBuffer can be read while the program still writes to it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// start runs the program, whose first argument is the name of the command.
func start(t *testing.T, env []string, stdin io.Reader, args ...string) *loop {
	t.Helper()

	l := &loop{t: t, Cmd: exec.Command(program, args...), done: make(chan struct{})}

	l.Env = append(os.Environ(), env...)
	l.Stdin = stdin
	l.Stdout = &l.stdout
	l.Stderr = &l.stderr

	if err := l.Start(); err != nil {
		t.Fatal(err)
	}

	go func() {
		l.err = l.Wait()
		close(l.done)
	}()

	t.Cleanup(func() {
		l.Process.Kill()
		<-l.done

		if t.Failed() {
			t.Logf("loop %s:\n%s", strings.Join(args, " "), &l.stderr)
		}
	})

	return l
}

// until waits for the program to print something.
func (l *loop) until(text string) {
	l.t.Helper()

	eventually(l.t, strconv.Quote(text), func() error {
		if strings.Contains(l.stdout.String()+l.stderr.String(), text) {
			return nil
		}

		select {
		case <-l.done:
			l.t.Fatalf("program ended early: %v", l.err)
		default:
		}

		return errors.New("not printed")
	})
}

// wait returns the exit code.
func (l *loop) wait() int {
	l.t.Helper()

	select {
	case <-l.done:
	case <-time.After(2 * time.Minute):
		l.t.Fatal("program does not end")
	}

	return l.ProcessState.ExitCode()
}

// interrupt presses Ctrl+C.
func (l *loop) interrupt() int {
	l.t.Helper()

	if err := l.Process.Signal(os.Interrupt); err != nil {
		l.t.Fatal(err)
	}

	return l.wait()
}

func eventually(t *testing.T, what string, check func() error) {
	t.Helper()

	var err error

	for deadline := time.Now().Add(90 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if err = check(); err == nil {
			return
		}
	}

	t.Fatalf("timed out waiting for %s: %v", what, err)
}

func freePort(t *testing.T) int {
	t.Helper()

	port, err := system.FreePort(0)

	if err != nil {
		t.Fatal(err)
	}

	return port
}

func get(url string) (string, error) {
	c := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := c.Get(url)

	if err != nil {
		return "", err
	}

	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)

	if err == nil && resp.StatusCode != http.StatusOK {
		err = errors.New(resp.Status)
	}

	return string(data), err
}

// checkWeb fails unless the address leads to the web server.
func checkWeb(t *testing.T, addr string) {
	t.Helper()

	eventually(t, addr, func() error {
		got, err := get("http://" + addr)

		if err == nil && !strings.Contains(got, "Welcome to nginx") {
			err = fmt.Errorf("got %q", got)
		}

		return err
	})
}

// checkHalfClose sends a request and closes its side before reading anything.
func checkHalfClose(t *testing.T, addr string) {
	t.Helper()

	conn, err := net.Dial("tcp", addr)

	if err != nil {
		t.Fatal(err)
	}

	defer conn.Close()
	conn.SetDeadline(time.Now().Add(10 * time.Second))

	io.WriteString(conn, "GET / HTTP/1.0\r\n\r\n")
	conn.(*net.TCPConn).CloseWrite()

	if got, err := io.ReadAll(conn); err != nil || !strings.Contains(string(got), "Welcome to nginx") {
		t.Errorf("got %q, %v", got, err)
	}
}

// checkNoPods fails if pods with this prefix remain.
func checkNoPods(t *testing.T, prefix string) {
	t.Helper()

	eventually(t, "pods to be gone", func() error {
		pods, err := client.CoreV1().Pods(namespace).List(t.Context(), metav1.ListOptions{})

		if err != nil {
			return err
		}

		for _, p := range pods.Items {
			if strings.HasPrefix(p.Name, prefix) {
				return fmt.Errorf("%s is %s", p.Name, p.Status.Phase)
			}
		}

		return nil
	})
}

func writeFile(t *testing.T, name, content string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(name, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, name string) string {
	t.Helper()

	data, err := os.ReadFile(name)

	if err != nil {
		t.Fatal(err)
	}

	return string(data)
}
