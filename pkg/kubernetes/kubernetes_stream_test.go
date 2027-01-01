package kubernetes

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/adrianliechti/go-cli/pty"

	"k8s.io/client-go/tools/remotecommand"
)

func TestStreamWithRedirectedIO(t *testing.T) {
	in := strings.NewReader("input")
	opts := remotecommand.StreamOptions{Tty: true, Stdin: in, Stdout: io.Discard}
	failure := errors.New("connection failed")
	err := streamWithTerminal(t.Context(), opts, func(_ context.Context, got remotecommand.StreamOptions) error {
		if got.Stdin != in || got.Stdout != opts.Stdout || !got.Tty {
			t.Fatalf("stream options changed: %+v", got)
		}
		if size := got.TerminalSizeQueue.Next(); size != nil {
			t.Fatalf("unexpected size with redirected streams: %+v", size)
		}
		return failure
	})
	if err != failure {
		t.Fatalf("got %v, want connection error", err)
	}
}

func TestStreamTerminalSizeQueue(t *testing.T) {
	if !pty.Supported {
		t.Skip("requires a pseudo-terminal")
	}
	master, slave, err := pty.Open()
	if errors.Is(err, errors.ErrUnsupported) {
		t.Skip(err)
	}
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()
	if err := pty.Setsize(master, &pty.Winsize{Cols: 103, Rows: 27}); err != nil {
		t.Fatal(err)
	}

	for _, cancelStream := range []bool{false, true} {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		opts := remotecommand.StreamOptions{Tty: true, Stdin: slave, Stdout: slave}
		var queue remotecommand.TerminalSizeQueue
		err := streamWithTerminal(ctx, opts, func(ctx context.Context, got remotecommand.StreamOptions) error {
			queue = got.TerminalSizeQueue
			size := queue.Next()
			if size == nil || size.Width != 103 || size.Height != 27 {
				t.Fatalf("initial size: %+v", size)
			}
			if cancelStream {
				cancel()
				<-ctx.Done()
			}
			return ctx.Err()
		})
		if err != ctx.Err() {
			t.Errorf("stream returned %v, want %v", err, ctx.Err())
		}
		if queue == nil {
			cancel()
			t.Fatalf("no stream started: %v", err)
		}
		stopped := make(chan *remotecommand.TerminalSize, 1)
		go func() { stopped <- queue.Next() }()
		select {
		case next := <-stopped:
			if next != nil {
				t.Errorf("unexpected resize after return: %+v", next)
			}
		case <-time.After(time.Second):
			t.Error("stream left a blocked resize watcher")
		}
		cancel()
	}
}

type fileWrapper struct{ io.Writer }

func (fileWrapper) File() *os.File { return os.Stdout }

func TestTerminalOf(t *testing.T) {
	for _, tt := range []struct {
		stream any
		want   *os.File
	}{
		{os.Stderr, os.Stderr},
		{fileWrapper{}, os.Stdout},
		{new(strings.Builder), nil},
		{nil, nil},
	} {
		if got := terminalOf(tt.stream); got != tt.want {
			t.Errorf("got %v for %T", got, tt.stream)
		}
	}
}
