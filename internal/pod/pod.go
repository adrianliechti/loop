// Package pod holds what the commands have in common that work through a
// temporary pod or the SSH server of a loop-tunnel container.
//
// Everything that keeps running in the background reports through a cancel
// cause: the first failure ends the context of the whole command, which then
// returns context.Cause instead of a bare "context canceled".
package pod

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/adrianliechti/loop/pkg/kubernetes"
	"github.com/adrianliechti/loop/pkg/ssh"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TunnelImage contains the SSH server and sshfs.
const TunnelImage = "ghcr.io/adrianliechti/loop-tunnel"

const (
	sshPort = 22

	requestTimeout = 30 * time.Second

	// These bound how long ConnectSSH waits for the server.
	attempts = 20
	interval = 250 * time.Millisecond
)

// Create creates a pod. Only if it succeeds does the pod belong to the caller,
// who must not delete it otherwise: another pod may have taken the name.
//
// The request is not interrupted by ctx, since that would leave it open whether
// there is a pod to delete.
func Create(ctx context.Context, client kubernetes.Client, pod *corev1.Pod) error {
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}

	ctx, cancel := CleanupContext(ctx)
	defer cancel()

	created, err := client.CoreV1().Pods(pod.Namespace).Create(ctx, pod, metav1.CreateOptions{})

	if err != nil {
		return err
	}

	// An admission controller may have changed it.
	*pod = *created

	return nil
}

// Delete removes a temporary pod at once.
func Delete(ctx context.Context, client kubernetes.Client, namespace, name string) error {
	err := client.CoreV1().Pods(namespace).Delete(ctx, name, metav1.DeleteOptions{
		GracePeriodSeconds: new(int64(0)),
	})

	if kubernetes.IsNotFound(err) {
		return nil
	}

	return err
}

// CleanupContext returns a context for the work left to do after ctx has ended,
// which is usually because of Ctrl+C.
func CleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), requestTimeout)
}

// ConnectSSH connects to the SSH server in a pod. It calls cancel when the
// connection ends. The caller must close it, which does not happen with ctx, so
// that it can still be used to clean up.
//
// The container running does not mean that the server is listening already, so
// this tries a few times.
func ConnectSSH(ctx context.Context, cancel context.CancelCauseFunc, client kubernetes.Client, namespace, name string) (*ssh.Client, error) {
	var result error

	for attempt := range attempts {
		if attempt > 0 {
			select {
			case <-time.After(interval):
			case <-ctx.Done():
			}
		}

		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}

		c, err := connectSSH(ctx, client, namespace, name)

		if err != nil {
			result = err
			continue
		}

		go func() {
			if err := c.Wait(); err != nil {
				cancel(fmt.Errorf("connection to pod lost: %w", err))
				return
			}

			cancel(errors.New("connection to pod lost"))
		}()

		return c, nil
	}

	return nil, fmt.Errorf("could not connect to pod %s/%s: %w", namespace, name, result)
}

func connectSSH(ctx context.Context, client kubernetes.Client, namespace, name string) (*ssh.Client, error) {
	conn, err := client.PodDial(ctx, namespace, name, sshPort)

	if err != nil {
		return nil, err
	}

	return ssh.NewClient(ctx, conn)
}

// Wait blocks until ctx ends. It returns what made the connection fail, or nil
// if the user has ended it.
func Wait(ctx context.Context) error {
	<-ctx.Done()

	if err := context.Cause(ctx); !errors.Is(err, context.Canceled) {
		return err
	}

	return nil
}
