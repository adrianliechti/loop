// Package ssh is a client for the SSH server of a loop-tunnel container.
package ssh

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

const (
	handshakeTimeout = 15 * time.Second

	// A lost connection, as after a laptop has slept, may otherwise go unnoticed
	// for minutes or even forever.
	keepaliveInterval = 15 * time.Second
	keepaliveTimeout  = 30 * time.Second
)

// Client is a connection that port forwards and commands share.
type Client struct {
	*ssh.Client
}

// NewClient establishes an SSH connection over conn, which belongs to the
// client from then on. It stays open until closed, even if ctx ends.
//
// The server is not authenticated, and neither are we: conn has to lead to the
// right place, which a port-forward of the Kubernetes API does.
func NewClient(ctx context.Context, conn net.Conn) (*Client, error) {
	config := &ssh.ClientConfig{
		User: "root",

		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	}

	handshake, cancel := context.WithTimeoutCause(ctx, handshakeTimeout, errors.New("ssh handshake timed out"))
	defer cancel()

	// Closing the connection is what gets a pending handshake to return.
	stop := context.AfterFunc(handshake, func() { conn.Close() })

	c, chans, reqs, err := ssh.NewClientConn(conn, conn.RemoteAddr().String(), config)

	if !stop() {
		return nil, context.Cause(handshake)
	}

	if err != nil {
		conn.Close()
		return nil, err
	}

	client := &Client{ssh.NewClient(c, chans, reqs)}

	go client.keepalive()

	return client, nil
}

// keepalive closes the connection if the server stops responding. It returns
// when the connection ends.
func (c *Client) keepalive() {
	closed := make(chan struct{})

	go func() {
		c.Wait()
		close(closed)
	}()

	ticker := time.NewTicker(keepaliveInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
		case <-closed:
			return
		}

		timeout := time.AfterFunc(keepaliveTimeout, func() {
			slog.Error("connection lost: ssh server does not respond")
			c.Close()
		})

		// The server refuses this unknown request, which is as good an answer.
		c.SendRequest("keepalive@openssh.com", true, nil)

		timeout.Stop()
	}
}

// Run executes a command and waits for it. The command is killed when ctx ends.
func (c *Client) Run(ctx context.Context, command string, stdin io.Reader, stdout, stderr io.Writer) error {
	session, err := c.NewSession()

	if err != nil {
		return err
	}

	defer session.Close()

	session.Stdin = stdin
	session.Stdout = stdout
	session.Stderr = stderr

	stop := context.AfterFunc(ctx, func() { session.Close() })
	defer stop()

	if err := session.Run(command); err != nil {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}

		return err
	}

	return nil
}

// Forward connects everyone who connects to l with an address that the server
// can reach. It returns when l is closed.
func (c *Client) Forward(l net.Listener, addr string) error {
	for {
		conn, err := l.Accept()

		if errors.Is(err, net.ErrClosed) {
			return nil
		}

		if err != nil {
			// Such as too many open files. Others may close theirs.
			slog.Error("could not accept connection", "address", l.Addr(), "error", err)
			time.Sleep(time.Second)

			continue
		}

		go func() {
			defer conn.Close()

			remote, err := c.Dial("tcp", addr)

			if err != nil {
				slog.Warn("could not forward connection", "target", addr, "error", err)
				return
			}

			defer remote.Close()

			pipe(conn, remote)
		}()
	}
}

// pipe copies in both directions until both sides are done. The end of one
// direction is passed on as a half-close instead of closing the connection:
// "docker run -i" and plain protocols like "send, shutdown, read the reply"
// keep reading after they have finished writing.
func pipe(a, b net.Conn) {
	var wg sync.WaitGroup

	for _, dir := range [][2]net.Conn{{a, b}, {b, a}} {
		wg.Go(func() {
			dst, src := dir[0], dir[1]

			_, err := io.Copy(dst, src)

			if half, ok := dst.(interface{ CloseWrite() error }); ok && err == nil {
				if half.CloseWrite() == nil {
					return
				}
			}

			// Nothing more can be exchanged, so unblock the other direction.
			a.Close()
			b.Close()
		})
	}

	wg.Wait()
}
