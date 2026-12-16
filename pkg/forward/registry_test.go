package forward

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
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

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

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
	for i := 0; i < 10; i++ {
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
