// Package remotemount makes local directories and the ports of containers
// available to and from a remote Docker daemon as they are needed.
package remotemount

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"sync"

	"github.com/adrianliechti/loop/pkg/ssh"
)

// Manager mounts each directory once, no matter how many containers use it.
type Manager struct {
	client *ssh.Client

	remoteRoot string

	// ctx ends when the manager is closed, and with it all attempts to mount.
	ctx    context.Context
	cancel context.CancelFunc

	mu        sync.Mutex
	closed    bool
	mounts    map[string]*mountState
	listeners map[string]net.Listener
}

// mountState tracks one directory's mount attempt so concurrent Resolve calls
// share a single attempt without holding the manager lock across remote I/O.
type mountState struct {
	ready chan struct{}

	mount *Mount
	err   error
}

// NewManager mounts directories below remoteRoot in the container that client
// is connected to.
func NewManager(client *ssh.Client, remoteRoot string) *Manager {
	ctx, cancel := context.WithCancel(context.Background())

	return &Manager{
		client:     client,
		remoteRoot: remoteRoot,

		ctx:    ctx,
		cancel: cancel,

		mounts:    make(map[string]*mountState),
		listeners: make(map[string]net.Listener),
	}
}

// Close closes all ports and unmounts all directories.
//
// The remote directories are left in place: containers created in this session
// keep a valid (if empty) bind source across daemon restarts.
func (m *Manager) Close() {
	m.cancel()

	m.mu.Lock()

	m.closed = true
	mounts, listeners := m.mounts, m.listeners
	m.mounts, m.listeners = nil, nil

	m.mu.Unlock()

	for _, l := range listeners {
		l.Close()
	}

	var wg sync.WaitGroup

	for source, state := range mounts {
		wg.Go(func() {
			<-state.ready

			if state.err != nil {
				return
			}

			if err := state.mount.Close(); err != nil {
				slog.Warn("could not unmount directory", "path", source, "error", err)
			}
		})
	}

	wg.Wait()
}

// Resolve returns the remote path for the source of a bind mount.
func (m *Manager) Resolve(ctx context.Context, source string) (string, error) {
	if !filepath.IsAbs(source) {
		return source, nil
	}

	source = filepath.Clean(source)
	info, err := os.Stat(source)

	if errors.Is(err, os.ErrNotExist) {
		// Match dockerd's -v semantics: a missing bind source is created as a
		// directory instead of failing the container create.
		if err := os.MkdirAll(source, 0o755); err != nil {
			return "", fmt.Errorf("bind source %q does not exist and could not be created: %w", source, err)
		}

		info, err = os.Stat(source)
	}

	if err != nil {
		return "", err
	}

	if info.IsDir() {
		return m.mount(ctx, source)
	}

	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("bind source %q is not a regular file or directory", source)
	}

	dir, name := filepath.Split(source)
	remote, err := m.mount(ctx, filepath.Clean(dir))

	if err != nil {
		return "", err
	}

	return path.Join(remote, name), nil
}

func (m *Manager) mount(ctx context.Context, source string) (string, error) {
	// The remote directory is derived from the local path only, so the same
	// bind source maps to the same path across sessions and containers created
	// earlier keep a resolvable (if unmounted) source after restarts.
	sum := sha256.Sum256([]byte(source))
	target := path.Join(m.remoteRoot, hex.EncodeToString(sum[:])[:16])

	m.mu.Lock()

	if m.closed {
		m.mu.Unlock()
		return "", net.ErrClosed
	}

	state, ok := m.mounts[source]

	if !ok {
		state = &mountState{ready: make(chan struct{})}
		m.mounts[source] = state

		// Others may wait for it as well, so it does not end with this request.
		go m.establish(source, target, state)
	}

	m.mu.Unlock()

	select {
	case <-state.ready:
		return target, state.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (m *Manager) establish(source, target string, state *mountState) {
	state.mount, state.err = NewMount(m.ctx, m.client, source, target)
	close(state.ready)

	if state.err == nil {
		<-state.mount.Done()
	}

	// Forget about it, so that the next container gets a fresh attempt.
	m.mu.Lock()
	defer m.mu.Unlock()

	if !m.closed {
		delete(m.mounts, source)

		if state.err == nil {
			slog.Error("directory is no longer mounted", "path", source, "error", state.mount.err)
		}
	}
}

// ForwardPort makes a remote port available on this machine.
func (m *Manager) ForwardPort(ctx context.Context, localAddr string, localPort, remotePort int) error {
	// An unset host IP defaults to loopback; explicit wildcard or IPv6
	// requests are honored so `-p 0.0.0.0:x:y` is reachable from the LAN as
	// docker reports it.
	if localAddr == "" {
		localAddr = "127.0.0.1"
	}

	addr := net.JoinHostPort(localAddr, strconv.Itoa(localPort))
	target := net.JoinHostPort("127.0.0.1", strconv.Itoa(remotePort))
	key := addr + "=" + target

	m.mu.Lock()
	defer m.mu.Unlock()

	if m.closed {
		return net.ErrClosed
	}

	if _, ok := m.listeners[key]; ok {
		return nil
	}

	l, err := net.Listen("tcp", addr)

	if err != nil {
		return err
	}

	m.listeners[key] = l

	go m.client.Forward(l, target)

	return nil
}
