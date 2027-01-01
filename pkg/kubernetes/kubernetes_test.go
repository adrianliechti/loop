package kubernetes

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"k8s.io/client-go/rest"
)

func TestMain(m *testing.M) {
	// The fake client does not implement streaming lists.
	os.Setenv("KUBE_FEATURE_WatchListClient", "false")

	os.Exit(m.Run())
}

// kubeconfig returns a file with a context per name, the first of which is the
// current one.
func kubeconfig(names ...string) string {
	var clusters, contexts strings.Builder

	for _, name := range names {
		fmt.Fprintf(&clusters, "- {name: %s, cluster: {server: 'https://%s.example.com', certificate-authority: %s.crt}}\n", name, name, name)
		fmt.Fprintf(&contexts, "- {name: %s, context: {cluster: %s, namespace: ns-%s}}\n", name, name, name)
	}

	return fmt.Sprintf("apiVersion: v1\nkind: Config\ncurrent-context: %s\nclusters:\n%scontexts:\n%s", names[0], &clusters, &contexts)
}

// Nobody looks at it in these tests.
const testCA = "-----BEGIN CERTIFICATE-----\n-----END CERTIFICATE-----\n"

func write(t *testing.T, name, content string) string {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	return name
}

// isolate keeps the configuration of whoever runs the tests out of them.
func isolate(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()

	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("KUBECONFIG", "")
	t.Setenv("KUBERNETES_SERVICE_HOST", "")

	return dir
}

func TestLoadConfig(t *testing.T) {
	dir := isolate(t)

	a := write(t, filepath.Join(dir, "a", "config"), kubeconfig("one"))
	b := write(t, filepath.Join(dir, "b", "config"), kubeconfig("two", "three"))

	for _, name := range []string{"a/one.crt", "b/two.crt", "b/three.crt"} {
		write(t, filepath.Join(dir, filepath.FromSlash(name)), testCA)
	}

	both := a + string(filepath.ListSeparator) + b

	for _, tt := range []struct {
		name string

		env, file, context string

		host, namespace, ca string
	}{
		{"file", "", a, "", "https://one.example.com", "ns-one", filepath.Join(dir, "a", "one.crt")},
		{"context", "", b, "three", "https://three.example.com", "ns-three", filepath.Join(dir, "b", "three.crt")},
		{"variable", b, "", "", "https://two.example.com", "ns-two", filepath.Join(dir, "b", "two.crt")},
		{"several files", both, "", "", "https://one.example.com", "ns-one", filepath.Join(dir, "a", "one.crt")},
		{"context of another file", both, "", "three", "https://three.example.com", "ns-three", filepath.Join(dir, "b", "three.crt")},
		{"file over variable", a, b, "", "https://two.example.com", "ns-two", filepath.Join(dir, "b", "two.crt")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("KUBECONFIG", tt.env)

			loader := loadConfig(tt.file, tt.context)
			config, err := loader.ClientConfig()

			if err != nil {
				t.Fatal(err)
			}

			namespace, _, err := loader.Namespace()

			if err != nil {
				t.Fatal(err)
			}

			if config.Host != tt.host || namespace != tt.namespace || config.CAFile != tt.ca {
				t.Errorf("got %s, %s, %s", config.Host, namespace, config.CAFile)
			}
		})
	}

	t.Run("contexts", func(t *testing.T) {
		t.Setenv("KUBECONFIG", both)

		contexts, err := ContextsFromFile("")

		want := []Context{{"one", "one", "ns-one"}, {"three", "three", "ns-three"}, {"two", "two", "ns-two"}}

		if err != nil || !slices.Equal(contexts, want) {
			t.Errorf("got %v, %v", contexts, err)
		}
	})
}

func TestNewErrors(t *testing.T) {
	dir := isolate(t)

	if _, err := New(); err == nil || !strings.Contains(err.Error(), "--kubeconfig") {
		t.Errorf("got %v, want one that tells what to do", err)
	}

	if _, err := NewFromFile(filepath.Join(dir, "missing"), ""); err == nil {
		t.Error("no error for a missing file")
	}

	if _, err := NewFromFile(write(t, filepath.Join(dir, "config"), kubeconfig("one")), "other"); err == nil || !strings.Contains(err.Error(), "other") {
		t.Errorf("got %v for a missing context", err)
	}

	if _, err := NewFromBytes([]byte("{"), ""); err == nil {
		t.Error("no error for an invalid file")
	}
}

func TestNewFromBytes(t *testing.T) {
	isolate(t)

	data := []byte("apiVersion: v1\nkind: Config\ncurrent-context: a\nclusters: [{name: a, cluster: {server: 'http://a'}}]\ncontexts: [{name: a, context: {cluster: a}}]")

	c, err := NewFromBytes(data, "")

	if err != nil {
		t.Fatal(err)
	}

	if c.Namespace() != "default" || c.Config().Host != "http://a" {
		t.Errorf("got %s, %s", c.Namespace(), c.Config().Host)
	}

	if contexts, err := ContextsFromBytes(data); err != nil || len(contexts) != 1 {
		t.Errorf("got %v, %v", contexts, err)
	}
}

func TestNewFromConfig(t *testing.T) {
	config := &rest.Config{Host: "http://localhost"}

	c, err := NewFromConfig(config, "")

	if err != nil {
		t.Fatal(err)
	}

	if config.QPS != 0 {
		t.Error("the configuration of the caller was changed")
	}

	if c.Config().QPS == 0 || c.Namespace() != "default" {
		t.Errorf("got %v requests/s in %q", c.Config().QPS, c.Namespace())
	}

	// Somebody who has set a limit wants that one.
	if c, err := NewFromConfig(&rest.Config{Host: "http://localhost", QPS: -1}, "a"); err != nil || c.Config().QPS != -1 || c.Namespace() != "a" {
		t.Errorf("got %v requests/s in %q, %v", c.Config().QPS, c.Namespace(), err)
	}
}

func TestConfigPath(t *testing.T) {
	dir := isolate(t)

	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")

	if got := ConfigPath(); filepath.Base(got) != "config" {
		t.Errorf("got %q without a variable", got)
	}

	t.Setenv("KUBECONFIG", a+string(filepath.ListSeparator)+b)

	if got := ConfigPath(); got != b {
		t.Errorf("got %q, want the last one as none exists", got)
	}

	write(t, a, kubeconfig("one"))

	if got := ConfigPath(); got != a {
		t.Errorf("got %q, want the one that exists", got)
	}
}

func TestCredentials(t *testing.T) {
	dir := t.TempDir()

	token := write(t, filepath.Join(dir, "token"), "secret\n")
	ca := write(t, filepath.Join(dir, "ca.crt"), testCA)

	for _, tt := range []struct {
		name   string
		config rest.Config

		host, port, url, token, ca string
	}{
		{"default port", rest.Config{Host: "https://a.example.com"}, "a.example.com", "443", "https://a.example.com", "", ""},
		{"plain", rest.Config{Host: "http://localhost"}, "localhost", "80", "http://localhost", "", ""},
		{"path", rest.Config{Host: "https://rancher:8443/k8s/c-1"}, "rancher", "8443", "https://rancher:8443/k8s/c-1", "", ""},
		{"ipv6", rest.Config{Host: "https://[::1]:6443"}, "::1", "6443", "https://[::1]:6443", "", ""},
		{"token", rest.Config{Host: "https://a", BearerToken: "abc"}, "a", "443", "https://a", "abc", ""},
		{"files", rest.Config{Host: "https://a", BearerTokenFile: token, TLSClientConfig: rest.TLSClientConfig{CAFile: ca}}, "a", "443", "https://a", "secret", testCA},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := &client{config: &tt.config}

			got, err := c.Credentials()

			if err != nil {
				t.Fatal(err)
			}

			if got.Host != tt.host || got.Port != tt.port || strings.TrimSuffix(got.URL.String(), "/") != tt.url || got.Token != tt.token || string(got.CAData) != tt.ca {
				t.Errorf("got %+v", got)
			}
		})
	}

	c := &client{config: &rest.Config{Host: "https://a", TLSClientConfig: rest.TLSClientConfig{CAFile: filepath.Join(dir, "missing")}}}

	if _, err := c.Credentials(); err == nil {
		t.Error("no error for a missing file")
	}
}
