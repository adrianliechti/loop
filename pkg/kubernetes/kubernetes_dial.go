package kubernetes

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/streaming/pkg/httpstream"
)

// PodDial connects to a port of a pod, like PodPortForward but without opening
// a local port that everyone on this machine could use.
//
// As with any port-forward, a refused connection is only noticed on first use.
func (c *client) PodDial(ctx context.Context, namespace, name string, port int) (net.Conn, error) {
	dialer, err := c.PodDialer(namespace, name)

	if err != nil {
		return nil, err
	}

	type result struct {
		conn httpstream.Connection
		err  error
	}

	// The dialer does not know about contexts.
	done := make(chan result, 1)

	go func() {
		conn, _, err := dialer.Dial(portforward.PortForwardProtocolV1Name)

		if err == nil && ctx.Err() != nil {
			conn.Close()
		}

		done <- result{conn, err}
	}()

	select {
	case r := <-done:
		if r.err != nil {
			return nil, r.err
		}

		return newStreamConn(r.conn, namespace+"/"+name, port)

	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

// streamConn is a single connection over a port-forward.
type streamConn struct {
	conn httpstream.Connection
	data httpstream.Stream

	remote string

	// reported is closed once the other side has told if it failed.
	reported chan struct{}
	failure  error

	closeOnce sync.Once
}

func newStreamConn(conn httpstream.Connection, pod string, port int) (net.Conn, error) {
	headers := http.Header{}
	headers.Set(corev1.StreamType, corev1.StreamTypeError)
	headers.Set(corev1.PortHeader, strconv.Itoa(port))
	headers.Set(corev1.PortForwardRequestIDHeader, "0")

	errorStream, err := conn.CreateStream(headers)

	if err != nil {
		conn.Close()
		return nil, err
	}

	// Nothing is ever sent on it.
	errorStream.Close()

	headers.Set(corev1.StreamType, corev1.StreamTypeData)

	data, err := conn.CreateStream(headers)

	if err != nil {
		conn.Close()
		return nil, err
	}

	c := &streamConn{
		conn: conn,
		data: data,

		remote:   fmt.Sprintf("%s:%d", pod, port),
		reported: make(chan struct{}),
	}

	go func() {
		// Ends without a message if the connection was closed in an orderly way.
		message, _ := io.ReadAll(errorStream)

		if len(message) > 0 {
			c.failure = errors.New(string(message))
		}

		close(c.reported)

		if c.failure != nil {
			// This does not necessarily end the data stream.
			c.Close()
		}
	}()

	return c, nil
}

func (c *streamConn) Read(p []byte) (int, error) {
	n, err := c.data.Read(p)

	return n, c.cause(err)
}

func (c *streamConn) Write(p []byte) (int, error) {
	n, err := c.data.Write(p)

	return n, c.cause(err)
}

// cause replaces the error of a closed stream by the reason it was closed for,
// which may arrive a moment later.
func (c *streamConn) cause(err error) error {
	if err == nil {
		return nil
	}

	select {
	case <-c.reported:
		return cmp.Or(c.failure, err)
	case <-time.After(time.Second):
		return err
	}
}

func (c *streamConn) CloseWrite() error {
	return c.data.Close()
}

func (c *streamConn) Close() error {
	var err error

	c.closeOnce.Do(func() {
		// Close would only end our side and leave a blocked Read waiting.
		c.data.Reset()
		err = c.conn.Close()
	})

	return err
}

func (c *streamConn) LocalAddr() net.Addr  { return streamAddr("") }
func (c *streamConn) RemoteAddr() net.Addr { return streamAddr(c.remote) }

func (c *streamConn) SetDeadline(time.Time) error      { return errors.ErrUnsupported }
func (c *streamConn) SetReadDeadline(time.Time) error  { return errors.ErrUnsupported }
func (c *streamConn) SetWriteDeadline(time.Time) error { return errors.ErrUnsupported }

type streamAddr string

func (streamAddr) Network() string  { return "kubernetes" }
func (a streamAddr) String() string { return string(a) }
