package kubernetes

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"

	"github.com/adrianliechti/go-cli/tty"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/remotecommand"
)

// podStream backs PodExec and PodAttach, which drive the two pod subresources
// that stream stdio and differ only in their request options. In interactive
// mode the local terminal is put in raw mode and its size is mirrored to the
// remote process.
func (c *client) podStream(ctx context.Context, namespace, name, container, subresource string, interactive bool, stdin io.Reader, stdout, stderr io.Writer, options func(container string) runtime.Object) error {
	namespace = c.namespaceOr(namespace)

	container, err := c.containerOr(ctx, namespace, name, container)

	if err != nil {
		return err
	}

	req := c.CoreV1().RESTClient().Post().Resource("pods").Name(name).Namespace(namespace).SubResource(subresource)

	req.VersionedParams(options(container), scheme.ParameterCodec)

	exec, err := c.createExecutor(req.URL())

	if err != nil {
		return err
	}

	streamOptions := remotecommand.StreamOptions{
		Tty: interactive,

		Stdin:  stdin,
		Stdout: stdout,
		Stderr: stderr,
	}

	if !interactive {
		return exec.StreamWithContext(ctx, streamOptions)
	}

	// A terminal has a single output that stderr is part of.
	streamOptions.Stderr = nil

	return streamWithTerminal(ctx, streamOptions, exec.StreamWithContext)
}

// containerOr resolves an empty container to the default one of the pod.
func (c *client) containerOr(ctx context.Context, namespace, name, container string) (string, error) {
	if container != "" {
		return container, nil
	}

	pod, err := c.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})

	if err != nil {
		return "", err
	}

	return DefaultContainer(*pod), nil
}

// createExecutor prefers WebSockets, which pass through more proxies and load
// balancers, and falls back to SPDY for servers that do not support them.
func (c *client) createExecutor(u *url.URL) (remotecommand.Executor, error) {
	primary, err := remotecommand.NewWebSocketExecutor(c.Config(), http.MethodGet, u.String())

	if err != nil {
		return nil, err
	}

	secondary, err := remotecommand.NewSPDYExecutor(c.Config(), http.MethodPost, u)

	if err != nil {
		return nil, err
	}

	return remotecommand.NewFallbackExecutor(primary, secondary, shouldFallbackToSPDY)
}

func streamWithTerminal(ctx context.Context, options remotecommand.StreamOptions, stream func(context.Context, remotecommand.StreamOptions) error) error {
	in, out := terminalOf(options.Stdin), terminalOf(options.Stdout)

	// Let the stream unwind on termination so its deferred cleanup restores
	// the terminal and stops the size queue even on a failed connection.
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGHUP, syscall.SIGTERM, syscall.SIGQUIT)
	defer stop()

	return tty.WithRaw(in, out, func() error {
		options.TerminalSizeQueue = terminalSizeQueue(tty.WatchSize(ctx, out, in))
		return stream(ctx, options)
	})
}

// terminalOf returns the file of a stream, which may also be a wrapper that has
// a method for it.
func terminalOf(stream any) *os.File {
	switch s := stream.(type) {
	case *os.File:
		return s
	case interface{ File() *os.File }:
		return s.File()
	}

	return nil
}

type terminalSizeQueue <-chan tty.Size

func (q terminalSizeQueue) Next() *remotecommand.TerminalSize {
	size, ok := <-q
	if !ok {
		return nil
	}
	return &remotecommand.TerminalSize{Width: uint16(size.Width), Height: uint16(size.Height)}
}
