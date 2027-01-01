//go:build integration

package test

import (
	"bufio"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/adrianliechti/loop/pkg/system"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func listen() (net.Listener, error) {
	return system.Listen(0)
}

func portOf(l net.Listener) int {
	return l.Addr().(*net.TCPAddr).Port
}

func TestConnect(t *testing.T) {
	if elevated, err := system.IsElevated(); err != nil || !elevated {
		t.Skip("requires to be root")
	}

	// Not the one of this machine, so names are looked up here.
	const original = "127.0.0.1 localhost\n\n# mine\n10.0.0.1 nas\n"

	hosts := filepath.Join(t.TempDir(), "hosts")
	writeFile(t, hosts, original)

	address := func(name string) string {
		scanner := bufio.NewScanner(strings.NewReader(readFile(t, hosts)))

		for scanner.Scan() {
			if fields := strings.Fields(scanner.Text()); len(fields) == 2 && fields[1] == name {
				return fields[0]
			}
		}

		return ""
	}

	l := start(t, []string{"HOSTS_PATH=" + hosts}, nil, "connect", "-n", namespace)

	eventually(t, "the hosts file", func() error {
		if address("web") == "" {
			return os.ErrNotExist
		}

		return nil
	})

	for _, tt := range []struct{ name, port string }{
		{"web", "8080"},
		{"web." + namespace, "8080"},
		{"web." + namespace + ".svc.cluster.local", "8080"},
		{"web-1.nodes", "80"},
		{"nodes." + namespace, "80"},
	} {
		if address(tt.name) == "" {
			t.Errorf("%s is missing in %s", tt.name, readFile(t, hosts))
			continue
		}

		checkWeb(t, net.JoinHostPort(address(tt.name), tt.port))
	}

	checkHalfClose(t, net.JoinHostPort(address("web"), "8080"))

	// Losing a pod must not go unnoticed for long.
	web := address("web")

	if err := client.CoreV1().Pods(namespace).Delete(t.Context(), "web-0", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}

	checkWeb(t, net.JoinHostPort(web, "8080"))

	if _, err := client.WaitForPod(t.Context(), namespace, "web-1"); err != nil {
		t.Fatal(err)
	}

	if got := address("web"); got != web {
		t.Errorf("the address changed from %s to %s", web, got)
	}

	if code := l.interrupt(); code != 0 {
		t.Errorf("got exit code %d after Ctrl+C", code)
	}

	if got := readFile(t, hosts); got != original {
		t.Errorf("the hosts file is not as it was: %q", got)
	}
}
