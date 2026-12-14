package forward

import (
	"context"
	"os"
	"path/filepath"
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
