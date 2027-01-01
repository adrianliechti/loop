package dockerproxy

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/adrianliechti/loop/pkg/system"
)

// startProxy returns the address of a proxy for the daemon that handler is.
func startProxy(t *testing.T, handler http.Handler, resolver Resolver) string {
	t.Helper()

	daemon := httptest.NewServer(handler)
	t.Cleanup(daemon.Close)

	return startProxyTo(t, func(context.Context) (net.Conn, error) {
		return net.Dial("tcp", daemon.Listener.Addr().String())
	}, resolver)
}

func startProxyTo(t *testing.T, dial func(context.Context) (net.Conn, error), resolver Resolver) string {
	t.Helper()

	l, err := system.Listen(0)

	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)

	go func() { done <- Serve(ctx, l, dial, resolver) }()

	t.Cleanup(func() {
		cancel()

		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Serve() = %v after it was cancelled", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("Serve() does not return")
		}
	})

	return l.Addr().String()
}

func post(t *testing.T, url, body string) (int, string) {
	t.Helper()

	resp, err := http.Post(url, "application/json", strings.NewReader(body))

	if err != nil {
		t.Fatal(err)
	}

	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)

	if err != nil {
		t.Fatal(err)
	}

	return resp.StatusCode, string(data)
}

func TestServe(t *testing.T) {
	addr := startProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)

		if int64(len(body)) != r.ContentLength {
			t.Errorf("got %d bytes, but %d were announced", len(body), r.ContentLength)
		}

		fmt.Fprintf(w, "%s %s", r.URL, body)
	}), fakeResolver{"/src": "/data/x"})

	create := `{"HostConfig":{"Binds":["/src:/app"]},"Image":"alpine"}`

	for path, want := range map[string]string{
		"/v1.50/containers/create?name=a":       `{"HostConfig":{"Binds":["/data/x:/app"]},"Image":"alpine"}`,
		"/containers/create":                    `{"HostConfig":{"Binds":["/data/x:/app"]},"Image":"alpine"}`,
		"/v1.50/images/create?fromImage=alpine": create,
	} {
		if code, got := post(t, "http://"+addr+path, create); code != http.StatusOK || got != path+" "+want {
			t.Errorf("got %d %q, want %q", code, got, path+" "+want)
		}
	}

	// The client shows the message of an error if it looks like one of Docker.
	code, got := post(t, "http://"+addr+"/containers/create", `{"HostConfig":{"Binds":["./src:/app"]}}`)

	var message struct{ Message string }

	if err := json.Unmarshal([]byte(got), &message); err != nil || code != http.StatusBadRequest || !strings.Contains(message.Message, "./src") {
		t.Errorf("got %d %q, %v", code, got, err)
	}
}

// "docker run -it", "exec" and "attach" turn the connection into a raw one, of
// which the client closes its half when the input ends.
func TestServeUpgrade(t *testing.T) {
	addr := startProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, buf, err := w.(http.Hijacker).Hijack()

		if err != nil {
			t.Error(err)
			return
		}

		defer conn.Close()

		io.WriteString(conn, "HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")

		input, _ := io.ReadAll(buf)
		fmt.Fprintf(conn, "got %s", input)
	}), fakeResolver{})

	conn, err := net.Dial("tcp", addr)

	if err != nil {
		t.Fatal(err)
	}

	defer conn.Close()
	conn.SetDeadline(time.Now().Add(10 * time.Second))

	io.WriteString(conn, "POST /v1.50/containers/a/attach?stream=1 HTTP/1.1\r\nHost: docker\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")

	r := bufio.NewReader(conn)
	resp, err := http.ReadResponse(r, nil)

	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("got %v, %v", resp, err)
	}

	io.WriteString(conn, "input")
	conn.(*net.TCPConn).CloseWrite()

	if got, err := io.ReadAll(r); err != nil || string(got) != "got input" {
		t.Errorf("got %q, %v", got, err)
	}
}

// "docker logs -f" and "docker events" have to arrive as they happen.
func TestServeStreams(t *testing.T) {
	release := make(chan struct{})

	addr := startProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "first\n")
		w.(http.Flusher).Flush()
		<-release
	}), fakeResolver{})

	resp, err := http.Get("http://" + addr + "/events")

	if err != nil {
		t.Fatal(err)
	}

	defer resp.Body.Close()

	line := make(chan string, 1)

	go func() {
		s, _ := bufio.NewReader(resp.Body).ReadString('\n')
		line <- s
	}()

	select {
	case got := <-line:
		if got != "first\n" {
			t.Errorf("got %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Error("the output is held back")
	}

	close(release)
}

func TestServeUnreachable(t *testing.T) {
	addr := startProxyTo(t, func(context.Context) (net.Conn, error) {
		return nil, errors.New("tunnel is gone")
	}, fakeResolver{})

	if code, got := post(t, "http://"+addr+"/_ping", ""); code != http.StatusBadGateway || !strings.Contains(got, "tunnel is gone") {
		t.Errorf("got %d %q", code, got)
	}
}

// The client pulls a missing image if the daemon says so, and not the proxy.
func TestServePublishAll(t *testing.T) {
	pulled := false

	resolver := &fakeResolverWithPorts{}

	addr := startProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case !pulled:
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"message":"No such image: me/app:1"}`)

		case r.Method == http.MethodGet:
			if r.URL.EscapedPath() != "/images/me%2Fapp:1/json" {
				t.Errorf("got %s", r.URL.EscapedPath())
			}

			io.WriteString(w, `{"Config":{"ExposedPorts":{"80/tcp":{},"53/udp":{}}}}`)

		default:
			io.Copy(w, r.Body)
		}
	}), resolver)

	create := `{"Image":"me/app:1","HostConfig":{"PublishAllPorts":true}}`

	if code, got := post(t, "http://"+addr+"/containers/create", create); code != http.StatusNotFound || !strings.Contains(got, "No such image") {
		t.Errorf("got %d %q", code, got)
	}

	if len(resolver.forwards) != 0 {
		t.Errorf("forwarded %v for nothing", resolver.forwards)
	}

	pulled = true

	if code, got := post(t, "http://"+addr+"/containers/create", create); code != http.StatusOK || len(resolver.forwards) != 1 || !strings.Contains(got, `"80/tcp"`) {
		t.Errorf("got %d %q, forwarded %v", code, got, resolver.forwards)
	}
}

func TestResolveDockerSocket(t *testing.T) {
	for _, source := range []string{"/var/run/docker.sock", "/run/docker.sock"} {
		data := fmt.Sprintf(`{"HostConfig":{"Binds":["%s:/var/run/docker.sock"],"Mounts":[{"Type":"bind","Source":"%s","Target":"/x"}]}}`, source, source)

		got, err := RewriteCreatePayload(t.Context(), []byte(data), fakeResolver{}, nil)

		want := `{"HostConfig":{"Binds":["/var/run/docker.sock:/var/run/docker.sock"],"Mounts":[{"Source":"/var/run/docker.sock","Target":"/x","Type":"bind"}]}}`

		if err != nil || string(got) != want {
			t.Errorf("got %s, %v", got, err)
		}
	}
}

// failingForwarder cannot open the first few ports it is asked for.
type failingForwarder struct {
	failures int
	ports    []int
}

func (f *failingForwarder) ForwardPort(_ context.Context, _ string, localPort, remotePort int) error {
	if localPort != remotePort {
		return fmt.Errorf("got ports %d and %d", localPort, remotePort)
	}

	if f.ports = append(f.ports, localPort); len(f.ports) <= f.failures {
		return errors.New("address already in use")
	}

	return nil
}

func TestForwardPort(t *testing.T) {
	// Somebody else was faster to take the port.
	f := &failingForwarder{failures: 2}

	if port, err := forwardPort(t.Context(), f, "127.0.0.1", ""); err != nil || len(f.ports) != 3 || port != f.ports[2] {
		t.Errorf("got %d, %v after trying %v", port, err, f.ports)
	}

	f = &failingForwarder{failures: 100}

	if _, err := forwardPort(t.Context(), f, "127.0.0.1", ""); err == nil || len(f.ports) > 10 {
		t.Errorf("got %v after trying %v", err, f.ports)
	}

	// A port that was asked for is not replaced by another one.
	f = &failingForwarder{failures: 1}

	if _, err := forwardPort(t.Context(), f, "127.0.0.1", "8080"); err == nil || len(f.ports) != 1 {
		t.Errorf("got %v after trying %v", err, f.ports)
	}

	// Left to the daemon to complain about
	for _, value := range []string{"x", "0", "70000", "90-80", "a-b", "80-"} {
		if port, err := forwardPort(t.Context(), &failingForwarder{}, "127.0.0.1", value); port != 0 || err != nil {
			t.Errorf("got %d, %v for %q", port, err, value)
		}
	}
}

func TestForwardPortRange(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")

	if err != nil {
		t.Fatal(err)
	}

	defer busy.Close()

	first := busy.Addr().(*net.TCPAddr).Port

	if first > 65000 {
		t.Skip("no room for a range")
	}

	f := &failingForwarder{}

	if port, err := forwardPort(t.Context(), f, "127.0.0.1", fmt.Sprintf("%d-%d", first, first+50)); err != nil || port <= first || port > first+50 {
		t.Errorf("got %d, %v; want the first free one after %d", port, err, first)
	}

	if _, err := forwardPort(t.Context(), f, "127.0.0.1", fmt.Sprintf("%d-%d", first, first)); err == nil {
		t.Error("no error although none is free")
	}
}
