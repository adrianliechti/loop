package docker

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/adrianliechti/go-cli"
	"github.com/adrianliechti/loop/internal/pod"
	"github.com/adrianliechti/loop/pkg/dockerproxy"
	"github.com/adrianliechti/loop/pkg/kubernetes"
	"github.com/adrianliechti/loop/pkg/remotemount"
	"github.com/adrianliechti/loop/pkg/system"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const dockerCommand = "docker"

type ConnectOptions struct {
	Namespace string
}

func Connect(ctx context.Context, client kubernetes.Client, name string, options *ConnectOptions) error {
	if options == nil {
		options = new(ConnectOptions)
	}

	if options.Namespace == "" {
		options.Namespace = client.Namespace()
	}

	if _, err := exec.LookPath(dockerCommand); err != nil {
		return fmt.Errorf("docker client is required: %w", err)
	}

	cli.Infof("★ Connecting to Docker instance '%s'", name)

	// Fail fast on unknown names: waiting for a pod of a daemon that was never
	// created would block forever.
	if _, err := client.AppsV1().StatefulSets(options.Namespace).Get(ctx, resourceName(name), metav1.GetOptions{}); err != nil {
		if kubernetes.IsNotFound(err) {
			return fmt.Errorf("docker instance %q not found in namespace %q", name, options.Namespace)
		}

		return err
	}

	podName := resourceName(name) + "-0"

	if _, err := client.WaitForPod(ctx, options.Namespace, podName); err != nil {
		return err
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	conn, err := pod.ConnectSSH(ctx, cancel, client, options.Namespace, podName)

	if err != nil {
		return err
	}

	defer conn.Close()

	dial := func(ctx context.Context) (net.Conn, error) {
		return conn.DialContext(ctx, "tcp", "127.0.0.1:2375")
	}

	if err := waitForDocker(ctx, dial); err != nil {
		return err
	}

	mounts := remotemount.NewManager(conn, "/data")
	defer mounts.Close()

	listener, err := system.Listen(2375)

	if err != nil {
		return err
	}

	go func() {
		cancel(dockerproxy.Serve(ctx, listener, dial, mounts))
	}()

	_, port, err := net.SplitHostPort(listener.Addr().String())

	if err != nil {
		return err
	}

	// The context name carries the local port so concurrent sessions against
	// the same instance each own a distinct context instead of force-removing
	// each other's.
	loopContext := fmt.Sprintf("loop-%s-%s", name, port)

	val, err := exec.Command(dockerCommand, "context", "show").Output()

	if err != nil {
		return fmt.Errorf("could not get current Docker context: %w", err)
	}

	previousContext := strings.TrimSpace(string(val))

	// This session owns the port, so a context named after it can only be left
	// over from one that was killed.
	if previousContext == loopContext {
		previousContext = "default"
	}

	runDocker("context", "rm", "-f", loopContext)

	defer func() {
		cli.Infof("★ Resetting Docker context to '%s'", previousContext)

		if err := runDocker("context", "use", previousContext); err != nil {
			cli.Warnf("★ Could not reset Docker context: %v", err)
		}

		runDocker("context", "rm", "-f", loopContext)
	}()

	cli.Infof("★ Setting Docker context to '%s'", loopContext)

	if err := runDocker("context", "create", loopContext, "--docker", "host=tcp://"+listener.Addr().String()); err != nil {
		return err
	}

	if err := runDocker("context", "use", loopContext); err != nil {
		return err
	}

	for _, name := range []string{"DOCKER_HOST", "DOCKER_CONTEXT"} {
		if os.Getenv(name) != "" {
			cli.Warnf("★ %s is set and overrides the Docker context", name)
		}
	}

	cli.Info("★ Press Ctrl+C to disconnect")

	return pod.Wait(ctx)
}

// waitForDocker waits for the daemon, which may take a while to start even if
// its container runs.
func waitForDocker(ctx context.Context, dial func(ctx context.Context) (net.Conn, error)) error {
	ctx, cancel := context.WithTimeoutCause(ctx, 30*time.Second, errors.New("timed out waiting for Docker daemon"))
	defer cancel()

	client := &http.Client{
		Timeout: 5 * time.Second,

		Transport: &http.Transport{
			DisableKeepAlives: true,

			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dial(ctx)
			},
		},
	}

	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker/_ping", nil)

		if err != nil {
			return err
		}

		if resp, err := client.Do(req); err == nil {
			resp.Body.Close()

			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}

		select {
		case <-time.After(250 * time.Millisecond):
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
}

func runDocker(args ...string) error {
	cmd := exec.Command(dockerCommand, args...)

	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("docker %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}

	return nil
}
