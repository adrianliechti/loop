package pod

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/adrianliechti/loop/internal/kubetest"
	"github.com/adrianliechti/loop/internal/sshtest"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestCreateAndDelete(t *testing.T) {
	client := kubetest.New()
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "mine"}}

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()

	if err := Create(cancelled, client, pod); !errors.Is(err, context.Canceled) || len(client.PodNames()) != 0 {
		t.Errorf("got %v and %v after Ctrl+C", err, client.PodNames())
	}

	if err := Create(t.Context(), client, pod); err != nil {
		t.Fatal(err)
	}

	if err := Create(t.Context(), client, pod); err == nil {
		t.Error("no error for a name that is taken")
	}

	// Once more, as the cluster may have deleted it already.
	for range 2 {
		if err := Delete(t.Context(), client, "mine", "a"); err != nil {
			t.Fatal(err)
		}
	}

	if got := client.PodNames(); len(got) != 0 {
		t.Errorf("got %v", got)
	}
}

func TestCleanupContext(t *testing.T) {
	parent, cancelParent := context.WithCancel(t.Context())
	cancelParent()

	ctx, cancel := CleanupContext(parent)
	defer cancel()

	if ctx.Err() != nil {
		t.Error("nothing could be cleaned up after Ctrl+C")
	}

	if _, ok := ctx.Deadline(); !ok {
		t.Error("cleaning up could take forever")
	}
}

func TestConnectSSH(t *testing.T) {
	client := kubetest.New()
	attempts := 0

	// The container runs, but the server in it takes a moment.
	client.Dial = func(name string, port int) (net.Conn, error) {
		if name != "a" || port != 22 {
			t.Errorf("connecting to %s:%d", name, port)
		}

		if attempts++; attempts < 3 {
			return nil, errors.New("connection refused")
		}

		return sshtest.Start(t, nil), nil
	}

	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)

	conn, err := ConnectSSH(ctx, cancel, client, "mine", "a")

	if err != nil {
		t.Fatal(err)
	}

	if attempts != 3 {
		t.Errorf("took %d attempts", attempts)
	}

	// Losing the connection ends the command, and says why.
	conn.Close()

	select {
	case <-ctx.Done():
		if err := Wait(ctx); err == nil {
			t.Error("no error for a lost connection")
		}
	case <-time.After(10 * time.Second):
		t.Error("nobody noticed")
	}
}

func TestConnectSSHFailure(t *testing.T) {
	client := kubetest.New()
	failure := errors.New("connection refused")

	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)

	client.Dial = func(string, int) (net.Conn, error) { return nil, failure }

	if _, err := ConnectSSH(ctx, cancel, client, "mine", "a"); !errors.Is(err, failure) {
		t.Errorf("got %v", err)
	}

	enough := errors.New("enough")
	time.AfterFunc(50*time.Millisecond, func() { cancel(enough) })

	if _, err := ConnectSSH(ctx, cancel, client, "mine", "a"); !errors.Is(err, enough) {
		t.Errorf("got %v", err)
	}
}

func TestWait(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(nil)

	if err := Wait(ctx); err != nil {
		t.Errorf("got %v although the user ended it", err)
	}
}
