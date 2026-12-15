package forward

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/streaming/pkg/httpstream"
)

// fakeStream is one half of an in-memory stream pair with half-close
// semantics: Close only ends this side's writes, like an SPDY stream.
type fakeStream struct {
	headers http.Header

	r *io.PipeReader
	w *io.PipeWriter

	peer *fakeStream
}

func newStreamPair(headers http.Header) (client, server *fakeStream) {
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()

	client = &fakeStream{headers: headers, r: s2cR, w: c2sW}
	server = &fakeStream{headers: headers, r: c2sR, w: s2cW}

	client.peer = server
	server.peer = client

	return client, server
}

func (s *fakeStream) Read(p []byte) (int, error)  { return s.r.Read(p) }
func (s *fakeStream) Write(p []byte) (int, error) { return s.w.Write(p) }
func (s *fakeStream) Close() error                { return s.w.Close() }
func (s *fakeStream) Headers() http.Header        { return s.headers }
func (s *fakeStream) Identifier() uint32          { return 0 }

func (s *fakeStream) Reset() error {
	s.r.CloseWithError(errors.New("stream reset"))
	s.w.CloseWithError(errors.New("stream reset"))
	s.peer.r.CloseWithError(errors.New("stream reset"))
	s.peer.w.CloseWithError(errors.New("stream reset"))

	return nil
}

// fakePod plays the kubelet side of the port-forward protocol: it pairs each
// connection's error and data streams by request ID and echoes lines back.
// A line "fail" makes it report an error on that connection, the way a
// broken pipe inside the pod surfaces.
type fakePod struct {
	mu    sync.Mutex
	dials int
	conns []*fakeConn

	// failCreate makes CreateStream fail on the given dial number (1-based)
	// without closing the connection, like a stalled upstream.
	failCreate int
}

func (p *fakePod) dial() (httpstream.Connection, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.dials++

	c := &fakeConn{
		pod:        p,
		closed:     make(chan bool),
		pending:    make(map[string]*fakeStream),
		failCreate: p.failCreate == p.dials,
	}

	p.conns = append(p.conns, c)

	return c, nil
}

func (p *fakePod) dialCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.dials
}

func (p *fakePod) conn(i int) *fakeConn {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.conns[i]
}

type fakeConn struct {
	pod *fakePod

	mu        sync.Mutex
	closed    chan bool
	closeOnce sync.Once
	pending   map[string]*fakeStream

	failCreate bool
}

func (c *fakeConn) CreateStream(headers http.Header) (httpstream.Stream, error) {
	if c.failCreate {
		return nil, errors.New("Timeout occurred")
	}

	select {
	case <-c.closed:
		return nil, errors.New("connection closed")
	default:
	}

	client, server := newStreamPair(headers.Clone())

	id := headers.Get(corev1.PortForwardRequestIDHeader)

	c.mu.Lock()
	defer c.mu.Unlock()

	switch headers.Get(corev1.StreamType) {
	case corev1.StreamTypeError:
		c.pending[id] = server
	case corev1.StreamTypeData:
		errorStream := c.pending[id]
		delete(c.pending, id)

		go c.serve(errorStream, server)
	}

	return client, nil
}

func (c *fakeConn) serve(errorStream, data *fakeStream) {
	defer errorStream.Close()
	defer data.Close()

	scanner := bufio.NewScanner(data)

	for scanner.Scan() {
		line := scanner.Text()

		if line == "fail" {
			errorStream.Write([]byte("write: broken pipe"))
			return
		}

		if _, err := data.Write([]byte(line + "\n")); err != nil {
			return
		}
	}
}

func (c *fakeConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return nil
}

func (c *fakeConn) isClosed() bool {
	select {
	case <-c.closed:
		return true
	default:
		return false
	}
}

func (c *fakeConn) CloseChan() <-chan bool             { return c.closed }
func (c *fakeConn) SetIdleTimeout(time.Duration)       {}
func (c *fakeConn) RemoveStreams(...httpstream.Stream) {}

func freePort(t *testing.T) int {
	t.Helper()

	l, err := net.Listen("tcp", "127.0.0.1:0")

	if err != nil {
		t.Fatal(err)
	}

	defer l.Close()

	return l.Addr().(*net.TCPAddr).Port
}

func startTestTunnel(t *testing.T, ctx context.Context, pod *fakePod) (*Tunnel, string) {
	t.Helper()

	aliasIP = func(context.Context, string) error { return nil }
	unaliasIP = func(context.Context, string) error { return nil }

	port := freePort(t)

	tunnel := NewTunnel(nil, "ns", "pod", "127.0.0.1", map[int]int{port: 8080}, nil)
	tunnel.dial = pod.dial

	if err := tunnel.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	return tunnel, net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
}

type echoClient struct {
	conn   net.Conn
	reader *bufio.Reader
}

func dialEcho(t *testing.T, addr string) *echoClient {
	t.Helper()

	conn, err := net.DialTimeout("tcp", addr, time.Second)

	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}

	conn.SetDeadline(time.Now().Add(5 * time.Second))

	return &echoClient{conn: conn, reader: bufio.NewReader(conn)}
}

func (c *echoClient) roundTrip(t *testing.T, msg string) {
	t.Helper()

	if _, err := c.conn.Write([]byte(msg + "\n")); err != nil {
		t.Fatalf("write %q: %v", msg, err)
	}

	got, err := c.reader.ReadString('\n')

	if err != nil {
		t.Fatalf("read reply to %q: %v", msg, err)
	}

	if got != msg+"\n" {
		t.Fatalf("reply = %q, want %q", got, msg+"\n")
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()

	deadline := time.Now().Add(3 * time.Second)

	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}

		time.Sleep(10 * time.Millisecond)
	}
}

// A single connection failing inside the pod must not take down the tunnel:
// other connections keep running and new ones are accepted.
func TestTunnelSurvivesConnectionError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pod := &fakePod{}
	tunnel, addr := startTestTunnel(t, ctx, pod)
	defer tunnel.Stop()

	long := dialEcho(t, addr)
	defer long.conn.Close()

	long.roundTrip(t, "hello")

	failing := dialEcho(t, addr)
	failing.conn.Write([]byte("fail\n"))

	// The failing connection is closed by the tunnel once the pod reports.
	if _, err := failing.reader.ReadString('\n'); err == nil {
		t.Fatal("failing connection got a reply, want it closed")
	}

	long.roundTrip(t, "still there")

	fresh := dialEcho(t, addr)
	defer fresh.conn.Close()

	fresh.roundTrip(t, "new connection")

	if got := pod.dialCount(); got != 2 {
		t.Fatalf("dials = %d, want 2 (failed upstream retired, fresh one dialed)", got)
	}

	if pod.conn(0).isClosed() {
		t.Fatal("retired upstream closed while a connection was still using it")
	}

	long.conn.Close()

	eventually(t, "retired upstream to close after its last connection", pod.conn(0).isClosed)

	if pod.conn(1).isClosed() {
		t.Fatal("current upstream closed")
	}
}

// An upstream that died (network change, sleep) is replaced by the next
// local connection instead of the tunnel staying down.
func TestTunnelRedialsDeadUpstream(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pod := &fakePod{}
	tunnel, addr := startTestTunnel(t, ctx, pod)
	defer tunnel.Stop()

	first := dialEcho(t, addr)
	first.roundTrip(t, "one")
	first.conn.Close()

	pod.conn(0).Close()

	second := dialEcho(t, addr)
	defer second.conn.Close()

	second.roundTrip(t, "two")

	if got := pod.dialCount(); got != 2 {
		t.Fatalf("dials = %d, want 2", got)
	}
}

// An upstream that is still open but no longer creates streams (the
// "Timeout occurred" case) is retired and the connection retried on a new one.
func TestTunnelRetriesStalledUpstream(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pod := &fakePod{failCreate: 1}
	tunnel, addr := startTestTunnel(t, ctx, pod)
	defer tunnel.Stop()

	c := dialEcho(t, addr)
	defer c.conn.Close()

	c.roundTrip(t, "through the retry")

	if got := pod.dialCount(); got != 2 {
		t.Fatalf("dials = %d, want 2", got)
	}

	eventually(t, "stalled upstream to close", pod.conn(0).isClosed)
}

// Handing off frees the port for a successor while the running connection
// finishes on the old upstream.
func TestTunnelHandOffDrains(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pod := &fakePod{}
	tunnel, addr := startTestTunnel(t, ctx, pod)

	running := dialEcho(t, addr)
	defer running.conn.Close()

	running.roundTrip(t, "before")

	tunnel.handOff()

	successor := NewTunnel(nil, "ns", "new-pod", "127.0.0.1", tunnel.ports, nil)
	successorPod := &fakePod{}
	successor.dial = successorPod.dial

	if err := successor.Start(ctx); err != nil {
		t.Fatalf("successor Start: %v", err)
	}

	defer successor.Stop()

	running.roundTrip(t, "after hand-off")

	fresh := dialEcho(t, addr)
	defer fresh.conn.Close()

	fresh.roundTrip(t, "on the successor")

	if successorPod.dialCount() != 1 {
		t.Fatalf("successor dials = %d, want 1", successorPod.dialCount())
	}

	running.conn.Close()

	eventually(t, "old upstream to close once drained", pod.conn(0).isClosed)
	eventually(t, "old session to finish", func() bool {
		select {
		case <-tunnel.session.finished:
			return true
		default:
			return false
		}
	})
}

// Stop cuts running connections and shutting down the parent context cuts
// connections a handed-off tunnel was still draining.
func TestTunnelShutdownClosesDrainingConnections(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())

	pod := &fakePod{}
	tunnel, addr := startTestTunnel(t, ctx, pod)

	running := dialEcho(t, addr)
	defer running.conn.Close()

	running.roundTrip(t, "hi")

	tunnel.handOff()
	cancel()

	eventually(t, "draining upstream to close on shutdown", pod.conn(0).isClosed)
}
