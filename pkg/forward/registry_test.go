package forward

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"k8s.io/streaming/pkg/httpstream"
)

func TestRefreshSkipsTunnelsWithoutPorts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hosts")

	if err := os.WriteFile(path, []byte("127.0.0.1 localhost\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HOSTS_PATH", path)

	var added []string

	r, err := NewRegistry("Test", nil, func(address string, hosts []string, ports []int) {
		added = append(added, address)
	}, nil)

	if err != nil {
		t.Fatal(err)
	}

	list := func(context.Context) ([]*Tunnel, error) {
		return []*Tunnel{
			NewTunnel(nil, "argocd", "argocd-application-controller-0", "127.0.0.2", map[int]int{}, []string{"metrics.argocd"}),
			NewTunnel(nil, "argocd", "argocd-application-controller-0", "127.0.0.3", nil, []string{"headless.argocd"}),
		}, nil
	}

	if err := r.refresh(context.Background(), list); err != nil {
		t.Fatalf("refresh: %v", err)
	}

	if len(r.tunnels) != 0 {
		t.Errorf("tunnels = %d, want 0", len(r.tunnels))
	}

	if len(added) != 0 {
		t.Errorf("addFunc called for %v, want no calls", added)
	}

	data, err := os.ReadFile(path)

	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(string(data), "argocd") {
		t.Errorf("hosts file has entries for port-less tunnels:\n%s", data)
	}
}

// A service moving to another pod keeps its address: the old tunnel is handed
// off (alias kept) and only an address that disappears is unaliased.
func TestRefreshHandsOffReplacedTunnels(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hosts")

	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HOSTS_PATH", path)

	var unaliased []string

	aliasIP = func(context.Context, string) error { return nil }
	unaliasIP = func(_ context.Context, address string) error {
		unaliased = append(unaliased, address)
		return nil
	}

	ctx := t.Context()

	r, err := NewRegistry("Test", nil, nil, nil)

	if err != nil {
		t.Fatal(err)
	}

	port := freePort(t)

	tunnelFor := func(pod string) *Tunnel {
		p := &fakePod{}
		tunnel := NewTunnel(nil, "ns", pod, "127.0.0.1", map[int]int{port: 8080}, []string{"svc.ns"})
		tunnel.dial = p.dial

		return tunnel
	}

	steps := [][]*Tunnel{
		{tunnelFor("pod-a")},
		{tunnelFor("pod-b")},
		{},
	}

	for i, desired := range steps {
		if err := r.refresh(ctx, func(context.Context) ([]*Tunnel, error) { return desired, nil }); err != nil {
			t.Fatalf("refresh %d: %v", i, err)
		}

		if i == 1 && len(unaliased) != 0 {
			t.Fatalf("replacing the pod unaliased %v, want the alias kept", unaliased)
		}
	}

	if len(unaliased) != 1 || unaliased[0] != "127.0.0.1" {
		t.Fatalf("unaliased = %v, want [127.0.0.1] once the address is gone", unaliased)
	}
}

func TestStoreChangesTriggerRefresh(t *testing.T) {
	r, err := NewRegistry("Test", nil, nil, nil)

	if err != nil {
		t.Fatal(err)
	}

	store := NewStore[struct{}]()
	store.OnChange(r.Trigger)

	// Many events collapse into one pending trigger and never block.
	for i := range 10 {
		store.set(strconv.Itoa(i), struct{}{})
	}

	select {
	case <-r.trigger:
	default:
		t.Fatal("store change did not trigger a refresh")
	}

	select {
	case <-r.trigger:
		t.Fatal("triggers were not coalesced")
	default:
	}
}

// A port that is in use on this machine must not take down the tunnels of all
// the other services, and is tried again later.
func TestRefreshContinuesAfterFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hosts")
	t.Setenv("HOSTS_PATH", path)

	aliasIP = func(context.Context, string) error { return nil }
	unaliasIP = func(context.Context, string) error { return nil }

	busy, err := net.Listen("tcp", "127.0.0.1:0")

	if err != nil {
		t.Fatal(err)
	}

	defer busy.Close()

	var log strings.Builder

	r, err := NewRegistry("Test", slog.New(slog.NewTextHandler(&log, nil)), nil, nil)

	if err != nil {
		t.Fatal(err)
	}

	defer func() {
		for _, tunnel := range r.tunnels {
			tunnel.Stop()
		}
	}()

	list := func(context.Context) ([]*Tunnel, error) {
		// Both use the same address on macOS and Windows, where just this one
		// exists. So they are told apart by name.
		failing := NewTunnel(nil, "ns", "a", "127.0.0.1", map[int]int{busy.Addr().(*net.TCPAddr).Port: 80}, []string{"failing.ns"})
		failing.dial = new(fakePod).dial

		working := NewTunnel(nil, "ns", "b", "localhost", map[int]int{freePort(t): 80}, []string{"working.ns"})
		working.dial = new(fakePod).dial

		return []*Tunnel{failing, working}, nil
	}

	// Twice, as the problem is likely to last
	for range 2 {
		if err := r.refresh(t.Context(), list); err != nil {
			t.Fatal(err)
		}
	}

	data, err := os.ReadFile(path)

	if err != nil {
		t.Fatal(err)
	}

	if got := string(data); strings.Contains(got, "failing.ns") || !strings.Contains(got, "working.ns") {
		t.Errorf("got %q", got)
	}

	if got := strings.Count(log.String(), "could not start tunnel"); got != 1 {
		t.Errorf("reported %d times:\n%s", got, &log)
	}

	busy.Close()

	if err := r.refresh(t.Context(), list); err != nil {
		t.Fatal(err)
	}

	if data, _ := os.ReadFile(path); !strings.Contains(string(data), "failing.ns") {
		t.Errorf("not started once the port is free: %q", data)
	}
}

// If the pod cannot be reached, it is most likely gone. So look for another one
// right away.
func TestDialFailureTriggersRefresh(t *testing.T) {
	t.Setenv("HOSTS_PATH", filepath.Join(t.TempDir(), "hosts"))

	aliasIP = func(context.Context, string) error { return nil }
	unaliasIP = func(context.Context, string) error { return nil }

	r, err := NewRegistry("Test", slog.New(slog.DiscardHandler), nil, nil)

	if err != nil {
		t.Fatal(err)
	}

	port := freePort(t)

	tunnel := NewTunnel(nil, "ns", "a", "127.0.0.1", map[int]int{port: 80}, []string{"a.ns"})
	tunnel.dial = func() (httpstream.Connection, error) { return nil, errors.New("pod not found") }

	if err := r.refresh(t.Context(), func(context.Context) ([]*Tunnel, error) { return []*Tunnel{tunnel}, nil }); err != nil {
		t.Fatal(err)
	}

	defer tunnel.Stop()

	conn, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))

	if err != nil {
		t.Fatal(err)
	}

	defer conn.Close()

	select {
	case <-r.trigger:
	case <-time.After(5 * time.Second):
		t.Error("nothing was triggered")
	}
}
