package ssh

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/adrianliechti/loop/internal/sshtest"
)

func connect(t *testing.T, exec sshtest.Exec) *Client {
	t.Helper()

	c, err := NewClient(t.Context(), sshtest.Start(t, exec))

	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { c.Close() })

	return c
}

func listen(t *testing.T) net.Listener {
	t.Helper()

	l, err := net.Listen("tcp", "127.0.0.1:0")

	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { l.Close() })

	return l
}

// forward returns an address that leads to handle through the SSH connection.
func forward(t *testing.T, c *Client, handle func(conn *net.TCPConn)) string {
	t.Helper()

	target, local := listen(t), listen(t)

	go func() {
		for {
			conn, err := target.Accept()

			if err != nil {
				return
			}

			go func() {
				defer conn.Close()
				handle(conn.(*net.TCPConn))
			}()
		}
	}()

	go c.Forward(local, target.Addr().String())

	return local.Addr().String()
}

func dial(t *testing.T, addr string) *net.TCPConn {
	t.Helper()

	conn, err := net.Dial("tcp", addr)

	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { conn.Close() })
	conn.SetDeadline(time.Now().Add(20 * time.Second))

	return conn.(*net.TCPConn)
}

// "echo foo | docker run -i alpine cat" closes its side first, and only then
// gets to read anything.
func TestForwardHalfClose(t *testing.T) {
	addr := forward(t, connect(t, nil), func(conn *net.TCPConn) {
		data, _ := io.ReadAll(conn)
		fmt.Fprintf(conn, "got %q", data)
	})

	conn := dial(t, addr)

	io.WriteString(conn, "foo")
	conn.CloseWrite()

	if got, err := io.ReadAll(conn); err != nil || string(got) != `got "foo"` {
		t.Errorf("got %q, %v", got, err)
	}
}

// The other way round: the server is done talking but keeps listening.
func TestForwardHalfCloseByServer(t *testing.T) {
	received := make(chan string, 1)

	addr := forward(t, connect(t, nil), func(conn *net.TCPConn) {
		io.WriteString(conn, "bye")
		conn.CloseWrite()

		data, _ := io.ReadAll(conn)
		received <- string(data)
	})

	conn := dial(t, addr)

	if got, err := io.ReadAll(conn); err != nil || string(got) != "bye" {
		t.Errorf("got %q, %v", got, err)
	}

	io.WriteString(conn, "late")
	conn.CloseWrite()

	select {
	case got := <-received:
		if got != "late" {
			t.Errorf("server got %q", got)
		}
	case <-time.After(10 * time.Second):
		t.Error("server did not get the end")
	}
}

func TestForwardConcurrent(t *testing.T) {
	addr := forward(t, connect(t, nil), func(conn *net.TCPConn) {
		io.Copy(conn, conn)
		conn.CloseWrite()
	})

	// More than fits into the windows of a channel, for each of them.
	data := make([]byte, 4<<20)
	rand.Read(data)

	var wg sync.WaitGroup

	for range 8 {
		conn := dial(t, addr)

		wg.Go(func() {
			conn.Write(data)
			conn.CloseWrite()
		})

		wg.Go(func() {
			if got, err := io.ReadAll(conn); err != nil || !bytes.Equal(got, data) {
				t.Errorf("got %d bytes that differ, %v", len(got), err)
			}
		})
	}

	wg.Wait()
}

func TestForwardUnreachable(t *testing.T) {
	c := connect(t, nil)

	target, local := listen(t), listen(t)
	target.Close()

	done := make(chan error, 1)
	go func() { done <- c.Forward(local, target.Addr().String()) }()

	// One after the other: a failure must not end the forward.
	for range 2 {
		conn := dial(t, local.Addr().String())

		if got, err := io.ReadAll(conn); len(got) > 0 || isTimeout(err) {
			t.Errorf("got %q, %v; want the connection to be closed", got, err)
		}
	}

	local.Close()

	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Forward() = %v after closing the listener", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("Forward() does not return after closing the listener")
	}
}

func isTimeout(err error) bool {
	e, ok := errors.AsType[net.Error](err)

	return ok && e.Timeout()
}

// When the SSH connection is lost, those that use it have to notice.
func TestForwardEndsWithClient(t *testing.T) {
	c := connect(t, nil)

	addr := forward(t, c, func(conn *net.TCPConn) {
		io.Copy(conn, conn)
	})

	conn := dial(t, addr)
	io.WriteString(conn, "x")

	if _, err := io.ReadFull(conn, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}

	c.Close()

	if _, err := conn.Read(make([]byte, 1)); err == nil || isTimeout(err) {
		t.Errorf("connection is still open: %v", err)
	}
}

func TestRun(t *testing.T) {
	c := connect(t, func(command string, stdin io.Reader, stdout, stderr io.Writer) uint32 {
		data, _ := io.ReadAll(stdin)

		fmt.Fprintf(stdout, "%s: %s", command, data)
		io.WriteString(stderr, "oops")

		if command == "false" {
			return 3
		}

		return 0
	})

	var stdout, stderr bytes.Buffer

	if err := c.Run(t.Context(), "cat", strings.NewReader("foo"), &stdout, &stderr); err != nil {
		t.Error(err)
	}

	if stdout.String() != "cat: foo" || stderr.String() != "oops" {
		t.Errorf("got %q and %q", &stdout, &stderr)
	}

	err := c.Run(t.Context(), "false", nil, io.Discard, io.Discard)

	if e, ok := errors.AsType[*ssh.ExitError](err); !ok || e.ExitStatus() != 3 {
		t.Errorf("got %v, want exit status 3", err)
	}
}

func TestRunCancelled(t *testing.T) {
	c := connect(t, func(_ string, stdin io.Reader, _, _ io.Writer) uint32 {
		select {}
	})

	cause := errors.New("enough")

	ctx, cancel := context.WithCancelCause(t.Context())
	time.AfterFunc(50*time.Millisecond, func() { cancel(cause) })

	if err := c.Run(ctx, "sleep", nil, nil, nil); !errors.Is(err, cause) {
		t.Errorf("got %v, want %v", err, cause)
	}
}

// Connecting to a port that accepts connections but never answers, which is
// what a port-forward to a container that is still starting may look like.
func TestHandshakeTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, server := net.Pipe()
		defer server.Close()

		go io.Copy(io.Discard, server)

		start := time.Now()
		_, err := NewClient(t.Context(), client)

		if err == nil || !strings.Contains(err.Error(), "timed out") {
			t.Errorf("got %v, want a timeout", err)
		}

		if d := time.Since(start); d != handshakeTimeout {
			t.Errorf("took %v, want %v", d, handshakeTimeout)
		}
	})
}

func TestHandshakeCancelled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, server := net.Pipe()
		defer server.Close()

		go io.Copy(io.Discard, server)

		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(time.Second, cancel)

		if _, err := NewClient(ctx, client); !errors.Is(err, context.Canceled) {
			t.Errorf("got %v, want %v", err, context.Canceled)
		}
	})
}

func TestHandshakeFailure(t *testing.T) {
	l := listen(t)

	go func() {
		conn, err := l.Accept()

		if err != nil {
			return
		}

		io.WriteString(conn, "HTTP/1.1 400 Bad Request\r\n\r\n")
		conn.Close()
	}()

	if _, err := NewClient(t.Context(), dial(t, l.Addr().String())); err == nil {
		t.Error("no error for a server that does not speak SSH")
	}
}

// pausedConn swallows everything once paused, as if the cable was pulled.
//
// Like a network, and unlike a pipe, it accepts data before the other side asks
// for it. SSH relies on that, as both sides start by talking.
type pausedConn struct {
	net.Conn

	buffer chan []byte
	done   chan struct{}
	paused atomic.Bool
}

func newPausedConn(conn net.Conn) *pausedConn {
	c := &pausedConn{Conn: conn, buffer: make(chan []byte, 100), done: make(chan struct{})}

	go func() {
		for {
			select {
			case p := <-c.buffer:
				if !c.paused.Load() {
					c.Conn.Write(p)
				}
			case <-c.done:
				return
			}
		}
	}()

	return c
}

func (c *pausedConn) Write(p []byte) (int, error) {
	c.buffer <- bytes.Clone(p)

	return len(p), nil
}

func TestKeepalive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, conn := net.Pipe()

		server := newPausedConn(conn)
		defer close(server.done)

		go sshtest.Serve(server, nil)

		c, err := NewClient(t.Context(), client)

		if err != nil {
			t.Fatal(err)
		}

		closed := make(chan struct{})

		go func() {
			c.Wait()
			close(closed)
		}()

		select {
		case <-closed:
			t.Fatal("connection was closed although the server responds")
		case <-time.After(time.Hour):
		}

		server.paused.Store(true)

		select {
		case <-closed:
		case <-time.After(keepaliveInterval + keepaliveTimeout + time.Second):
			t.Error("connection is still open although the server does not respond")
		}

		c.Close()
		conn.Close()
	})
}
