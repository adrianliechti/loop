package remotemount

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/adrianliechti/loop/internal/sshtest"
	"github.com/adrianliechti/loop/pkg/ssh"
)

// container stands in for the one with sshfs.
type container struct {
	// fail is what the command reports instead of mounting.
	fail string

	// hang makes it neither succeed nor fail.
	hang bool

	started, stopped atomic.Int32
}

func (c *container) exec(command string, stdin io.Reader, stdout, stderr io.Writer) uint32 {
	c.started.Add(1)
	defer c.stopped.Add(1)

	if c.hang {
		io.Copy(io.Discard, stdin)
		return 0
	}

	if c.fail != "" {
		fmt.Fprintln(stderr, c.fail)
		return 1
	}

	// As sshfs does, mount only once the server has responded.
	stdout.Write([]byte{0, 0, 0, 5, 1, 0, 0, 0, 3})

	var size uint32

	if binary.Read(stdin, binary.BigEndian, &size) != nil {
		return 1
	}

	if _, err := io.CopyN(io.Discard, stdin, int64(size)); err != nil {
		return 1
	}

	fmt.Fprintln(stderr, "mounted")
	io.Copy(io.Discard, stdin)

	return 0
}

func (c *container) client(t *testing.T) *ssh.Client {
	t.Helper()

	client, err := ssh.NewClient(t.Context(), sshtest.Start(t, c.exec))

	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { client.Close() })

	return client
}

func wait(t *testing.T, what string, done func() bool) {
	t.Helper()

	for range 500 {
		if done() {
			return
		}

		time.Sleep(10 * time.Millisecond)
	}

	t.Fatal("timed out waiting for", what)
}

func TestResolve(t *testing.T) {
	c := new(container)
	m := NewManager(c.client(t), "/data")

	dir := t.TempDir()
	file := filepath.Join(dir, "config.yaml")

	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	resolve := func(source string) string {
		t.Helper()

		target, err := m.Resolve(t.Context(), source)

		if err != nil {
			t.Fatal(err)
		}

		return target
	}

	target := resolve(dir)

	if !strings.HasPrefix(target, "/data/") || strings.Contains(target, `\`) {
		t.Errorf("directory is at %q", target)
	}

	// A file is available through its directory, which is mounted just once.
	if got := resolve(file); got != target+"/config.yaml" {
		t.Errorf("file is at %q, want it below %q", got, target)
	}

	if got := resolve(dir + string(filepath.Separator)); got != target {
		t.Errorf("got %q for the same directory, want %q", got, target)
	}

	if got := c.started.Load(); got != 1 {
		t.Errorf("mounted %d times", got)
	}

	// Like the one of Docker, this creates what is missing.
	missing := filepath.Join(dir, "a", "b")

	if got := resolve(missing); got == target {
		t.Errorf("different directories share %q", got)
	}

	if info, err := os.Stat(missing); err != nil || !info.IsDir() {
		t.Error("directory was not created")
	}

	if got := resolve("volume"); got != "volume" {
		t.Errorf("name of a volume became %q", got)
	}

	m.Close()

	if started, stopped := c.started.Load(), c.stopped.Load(); started != stopped {
		t.Errorf("%d of %d mounts are left", started-stopped, started)
	}

	if _, err := m.Resolve(t.Context(), dir); !errors.Is(err, net.ErrClosed) {
		t.Errorf("got %v after closing", err)
	}
}

func TestResolveConcurrent(t *testing.T) {
	c := new(container)
	m := NewManager(c.client(t), "/data")
	defer m.Close()

	dir := t.TempDir()

	var wg sync.WaitGroup

	for range 20 {
		wg.Go(func() {
			if _, err := m.Resolve(t.Context(), dir); err != nil {
				t.Error(err)
			}
		})
	}

	wg.Wait()

	if got := c.started.Load(); got != 1 {
		t.Errorf("mounted %d times", got)
	}
}

func TestResolveFailure(t *testing.T) {
	c := &container{fail: "fuse: device not found"}
	m := NewManager(c.client(t), "/data")
	defer m.Close()

	dir := t.TempDir()

	for want := range int32(2) {
		_, err := m.Resolve(t.Context(), dir)

		// It has to say what and why.
		if err == nil || !strings.Contains(err.Error(), c.fail) || !strings.Contains(err.Error(), dir) {
			t.Fatalf("got %v", err)
		}

		if got := c.started.Load(); got != want+1 {
			t.Errorf("tried %d times, want %d", got, want+1)
		}

		// The next container gets a fresh attempt.
		wait(t, "the failure to be forgotten", func() bool {
			m.mu.Lock()
			defer m.mu.Unlock()

			return len(m.mounts) == 0
		})
	}
}

func TestResolveAfterLoss(t *testing.T) {
	c := new(container)
	m := NewManager(c.client(t), "/data")
	defer m.Close()

	dir := t.TempDir()
	first, err := m.Resolve(t.Context(), dir)

	if err != nil {
		t.Fatal(err)
	}

	// As if sshfs had crashed
	m.mu.Lock()
	state := m.mounts[dir]
	m.mu.Unlock()

	state.mount.Close()

	wait(t, "the mount to be forgotten", func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()

		return len(m.mounts) == 0
	})

	// Containers from before have to find it in the same place.
	if second, err := m.Resolve(t.Context(), dir); err != nil || second != first {
		t.Errorf("got %q, %v; want %q", second, err, first)
	}

	if got := c.started.Load(); got != 2 {
		t.Errorf("mounted %d times, want 2", got)
	}
}

func TestResolveCancelled(t *testing.T) {
	c := &container{hang: true}
	m := NewManager(c.client(t), "/data")

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	if _, err := m.Resolve(ctx, t.TempDir()); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("got %v", err)
	}

	// Somebody who presses Ctrl+C does not want to wait for it either.
	start := time.Now()
	m.Close()

	if d := time.Since(start); d > mountTimeout/2 {
		t.Errorf("closing took %v", d)
	}
}

func TestNewMountCancelled(t *testing.T) {
	c := &container{hang: true}
	client := c.client(t)

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	if _, err := NewMount(ctx, client, t.TempDir(), "/data"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("got %v", err)
	}
}

func TestNewMountMissingDirectory(t *testing.T) {
	if _, err := NewMount(t.Context(), nil, filepath.Join(t.TempDir(), "missing"), "/data"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("got %v", err)
	}
}

func TestForwardPort(t *testing.T) {
	m := NewManager(new(container).client(t), "/data")

	target, err := net.Listen("tcp", "127.0.0.1:0")

	if err != nil {
		t.Fatal(err)
	}

	defer target.Close()

	go func() {
		for {
			conn, err := target.Accept()

			if err != nil {
				return
			}

			io.WriteString(conn, "hello")
			conn.Close()
		}
	}()

	free, err := net.Listen("tcp", "127.0.0.1:0")

	if err != nil {
		t.Fatal(err)
	}

	local := free.Addr().(*net.TCPAddr).Port
	remote := target.Addr().(*net.TCPAddr).Port

	if err := m.ForwardPort(t.Context(), "", local, remote); err == nil {
		t.Error("no error for a port in use")
	}

	free.Close()

	// A container that is started again asks for the same port.
	for range 2 {
		if err := m.ForwardPort(t.Context(), "", local, remote); err != nil {
			t.Fatal(err)
		}
	}

	conn, err := net.Dial("tcp", free.Addr().String())

	if err != nil {
		t.Fatal(err)
	}

	if got, _ := io.ReadAll(conn); string(got) != "hello" {
		t.Errorf("got %q", got)
	}

	m.Close()

	if conn, err := net.Dial("tcp", free.Addr().String()); err == nil {
		conn.Close()
		t.Error("port is still open after closing")
	}

	if err := m.ForwardPort(t.Context(), "", local, remote); !errors.Is(err, net.ErrClosed) {
		t.Errorf("got %v after closing", err)
	}
}
