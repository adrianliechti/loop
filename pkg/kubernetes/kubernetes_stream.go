package kubernetes

import (
	"context"
	"fmt"
	"io"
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
// that stream stdio over SPDY and differ only in their request options. An
// empty container defaults to the pod's first one. In interactive mode the local
// terminal is put in raw mode and its size is mirrored to the remote process.
func (c *client) podStream(ctx context.Context, namespace, name, container, subresource string, interactive bool, stdin io.Reader, stdout, stderr io.Writer, options func(container string) runtime.Object) error {
	if container == "" {
		pod, err := c.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})

		if err != nil {
			return err
		}

		if len(pod.Spec.Containers) == 0 {
			return fmt.Errorf("pod %s/%s has no containers", namespace, name)
		}

		container = pod.Spec.Containers[0].Name
	}

	req := c.CoreV1().RESTClient().Post().Resource("pods").Name(name).Namespace(namespace).SubResource(subresource)

	req.VersionedParams(options(container), scheme.ParameterCodec)

	exec, err := remotecommand.NewSPDYExecutor(c.Config(), "POST", req.URL())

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

	return streamWithTerminal(ctx, streamOptions, exec.StreamWithContext)
}

func streamWithTerminal(ctx context.Context, options remotecommand.StreamOptions, stream func(context.Context, remotecommand.StreamOptions) error) error {
	in, _ := options.Stdin.(*os.File)
	out, _ := options.Stdout.(*os.File)

	// Let the stream unwind on termination so its deferred cleanup restores
	// the terminal and stops the size queue even on a failed connection.
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGHUP, syscall.SIGTERM, syscall.SIGQUIT)
	defer stop()

	return tty.WithRaw(in, out, func() error {
		options.TerminalSizeQueue = terminalSizeQueue(tty.WatchSize(ctx, out, in))
		return stream(ctx, options)
	})
}

type terminalSizeQueue <-chan tty.Size

func (q terminalSizeQueue) Next() *remotecommand.TerminalSize {
	size, ok := <-q
	if !ok {
		return nil
	}
	return &remotecommand.TerminalSize{Width: uint16(size.Width), Height: uint16(size.Height)}
}
