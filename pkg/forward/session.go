package forward

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"sync"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/streaming/pkg/httpstream"
)

// portForwardProtocol is the port-forward subprotocol spoken over the
// multiplexed connection (see k8s.io/client-go/tools/portforward).
const portForwardProtocol = "portforward.k8s.io"

// errStreamSetup marks a failure to open a connection's streams. Nothing has
// been sent to the pod at that point, so the connection can safely be retried
// over a fresh upstream connection.
var errStreamSetup = errors.New("failed to create port-forward stream")

// session hands out the multiplexed port-forward connection to one pod and
// replaces it when it goes bad.
//
// client-go's PortForwarder closes the whole connection, and with it its
// listeners and every other in-flight connection, as soon as any single
// forwarded connection reports an error. Something as harmless as a browser
// aborting a request ("broken pipe" inside the pod) thus took down the entire
// tunnel. Here a failing upstream connection is only retired: new local
// connections get a fresh one, while connections already running on the old
// one are left to finish, and it is closed once the last of them is done.
type session struct {
	dial   func() (httpstream.Connection, error)
	logger *slog.Logger

	mu sync.Mutex

	current *upstream
	all     map[*upstream]struct{}

	requestID int

	draining bool
	closed   bool

	finished     chan struct{}
	finishedOnce sync.Once
}

// upstream is one multiplexed connection plus the number of local
// connections currently using it.
type upstream struct {
	conn    httpstream.Connection
	active  int
	retired bool
}

func newSession(dial func() (httpstream.Connection, error), logger *slog.Logger) *session {
	if logger == nil {
		logger = slog.Default()
	}

	return &session{
		dial:   dial,
		logger: logger,

		all: make(map[*upstream]struct{}),

		finished: make(chan struct{}),
	}
}

// acquire returns the current upstream connection, dialing one if there is
// none or the current one has closed, and reserves it for one local
// connection. Every successful acquire must be paired with a release.
func (s *session) acquire() (*upstream, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed || s.draining {
		return nil, 0, net.ErrClosed
	}

	if s.current != nil && isClosed(s.current.conn) {
		s.retireLocked(s.current)
	}

	if s.current == nil {
		// Dialing under the lock is deliberate: concurrent local connections
		// all need the same upstream, so they wait for one dial instead of
		// each opening their own.
		conn, err := s.dial()

		if err != nil {
			return nil, 0, err
		}

		u := &upstream{conn: conn}

		s.current = u
		s.all[u] = struct{}{}
	}

	s.current.active++
	s.requestID++

	return s.current, s.requestID, nil
}

func (s *session) release(u *upstream) {
	s.mu.Lock()
	defer s.mu.Unlock()

	u.active--

	if u.retired && u.active == 0 {
		s.closeLocked(u)
	}
}

// retire stops handing out u. It is closed once its last user releases it.
func (s *session) retire(u *upstream) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.retireLocked(u)
}

func (s *session) retireLocked(u *upstream) {
	if s.current == u {
		s.current = nil
	}

	if u.retired {
		return
	}

	u.retired = true

	if u.active == 0 {
		s.closeLocked(u)
	}
}

func (s *session) closeLocked(u *upstream) {
	if _, ok := s.all[u]; !ok {
		return
	}

	delete(s.all, u)
	u.conn.Close()

	if s.draining && len(s.all) == 0 {
		s.finish()
	}
}

// drain stops accepting new local connections and lets the running ones
// finish; the session is finished once the last upstream has closed.
func (s *session) drain() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.draining = true

	if s.current != nil {
		s.retireLocked(s.current)
	}

	if len(s.all) == 0 {
		s.finish()
	}
}

// close tears down every upstream connection, cutting any running transfer.
func (s *session) close() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.closed = true
	s.current = nil

	for u := range s.all {
		delete(s.all, u)
		u.conn.Close()
	}

	s.finish()
}

func (s *session) finish() {
	s.finishedOnce.Do(func() {
		close(s.finished)
	})
}

// serve forwards one local connection to remotePort on the pod.
func (s *session) serve(conn net.Conn, remotePort int) {
	defer conn.Close()

	// One retry covers an upstream that died since it was last used (network
	// change, laptop sleep, API server restart): stream setup fails on it
	// without anything having been sent, so the connection goes through a
	// freshly dialed one instead of being refused.
	for attempt := 0; attempt < 2; attempt++ {
		u, requestID, err := s.acquire()

		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				s.logger.Warn("failed to connect to pod", "port", remotePort, "error", err)
			}

			return
		}

		err = forwardConn(u.conn, conn, remotePort, requestID)

		if err != nil {
			// Whatever went wrong, the upstream is no longer trusted for new
			// connections, matching client-go's own reaction, but the other
			// connections on it are left to finish.
			s.retire(u)
		}

		s.release(u)

		if errors.Is(err, errStreamSetup) {
			s.logger.Debug("port-forward stream setup failed, retrying on a new connection", "port", remotePort, "error", err)
			continue
		}

		if err != nil {
			s.logger.Debug("port-forward connection failed", "port", remotePort, "error", err)
		}

		return
	}
}

// forwardConn copies one local connection over a pair of streams on conn,
// following the protocol client-go's PortForwarder.handleConnection speaks.
func forwardConn(conn httpstream.Connection, local net.Conn, port, requestID int) error {
	headers := http.Header{}
	headers.Set(corev1.StreamType, corev1.StreamTypeError)
	headers.Set(corev1.PortHeader, strconv.Itoa(port))
	headers.Set(corev1.PortForwardRequestIDHeader, strconv.Itoa(requestID))

	errorStream, err := conn.CreateStream(headers)

	if err != nil {
		return fmt.Errorf("%w: %w", errStreamSetup, err)
	}

	// Only read from; closing our side tells the server we will not write.
	errorStream.Close()

	errorChan := make(chan error, 1)

	go func() {
		message, err := io.ReadAll(errorStream)

		switch {
		case err != nil:
			errorChan <- fmt.Errorf("error reading from error stream: %w", err)
		case len(message) > 0:
			errorChan <- fmt.Errorf("error forwarding port %d: %s", port, message)
		default:
			errorChan <- nil
		}
	}()

	headers.Set(corev1.StreamType, corev1.StreamTypeData)

	dataStream, err := conn.CreateStream(headers)

	if err != nil {
		errorStream.Reset()
		conn.RemoveStreams(errorStream)

		return fmt.Errorf("%w: %w", errStreamSetup, err)
	}

	defer conn.RemoveStreams(dataStream, errorStream)

	localError := make(chan struct{})
	remoteDone := make(chan struct{})

	go func() {
		// Remote to local; ends when the pod side closes or the stream is reset.
		io.Copy(local, dataStream)
		close(remoteDone)
	}()

	go func() {
		// Local to remote; closing the stream signals EOF to the pod.
		defer dataStream.Close()

		if _, err := io.Copy(dataStream, local); err != nil && !errors.Is(err, net.ErrClosed) {
			close(localError)
		}
	}()

	select {
	case <-remoteDone:
	case <-localError:
	}

	// Reset before waiting on the error stream: unsent data would otherwise
	// block the connection and with it the error stream.
	dataStream.Reset()

	return <-errorChan
}

func isClosed(conn httpstream.Connection) bool {
	select {
	case <-conn.CloseChan():
		return true
	default:
		return false
	}
}
