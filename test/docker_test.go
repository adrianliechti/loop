//go:build integration

package test

import (
	"bytes"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/util/rand"
)

// docker runs the client with a configuration of its own, of which the program
// changes the current context.
type docker struct {
	env []string
}

func (d docker) command(args ...string) *exec.Cmd {
	cmd := exec.Command("docker", args...)
	cmd.Env = append(os.Environ(), d.env...)

	return cmd
}

func (d docker) try(stdin string, args ...string) (string, error) {
	cmd := d.command(args...)
	cmd.Stdin = strings.NewReader(stdin)

	out, err := cmd.CombinedOutput()

	return strings.TrimSpace(string(out)), err
}

func (d docker) run(t *testing.T, args ...string) string {
	t.Helper()

	out, err := d.try("", args...)

	if err != nil {
		t.Fatalf("docker %s: %v: %s", strings.Join(args, " "), err, out)
	}

	return out
}

// check runs a container and compares its output.
func (d docker) check(t *testing.T, want string, args ...string) {
	t.Helper()

	if got := d.run(t, append([]string{"run", "--rm"}, args...)...); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// container starts one in the background and returns its name.
func (d docker) container(t *testing.T, args ...string) string {
	t.Helper()

	name := "test-" + rand.String(7)
	t.Cleanup(func() { d.try("", "rm", "-f", name) })

	d.run(t, append([]string{"run", "-d", "--name", name}, args...)...)

	return name
}

// pull gets an image from its registry, or from this machine if the cluster has
// no access to it.
func (d docker) pull(t *testing.T, image string) {
	t.Helper()

	out, err := d.try("", "pull", "-q", image)

	if err == nil {
		return
	}

	save := exec.Command("docker", "save", image)
	load := d.command("load", "-q")

	var stderr bytes.Buffer
	save.Stderr, load.Stderr = &stderr, &stderr

	if load.Stdin, err = save.StdoutPipe(); err != nil {
		t.Fatal(err)
	}

	if err := load.Start(); err != nil {
		t.Fatal(err)
	}

	saveErr := save.Run()

	if err := load.Wait(); err != nil || saveErr != nil {
		t.Fatalf("could not pull %s: %s, nor copy it: %s", image, out, &stderr)
	}
}

func TestDocker(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip(err)
	}

	d := docker{env: []string{"DOCKER_CONFIG=" + t.TempDir(), "DOCKER_HOST=", "DOCKER_CONTEXT="}}

	command := func(args ...string) *loop {
		return start(t, d.env, nil, append([]string{"docker"}, args...)...)
	}

	if code := command("create", "test", "-n", namespace, "--storage", "1Gi").wait(); code != 0 {
		t.Fatalf("got exit code %d", code)
	}

	list := command("list", "-n", namespace)

	if code := list.wait(); code != 0 || strings.TrimSpace(list.stdout.String()) != "test" {
		t.Errorf("got %q and exit code %d", list.stdout.String(), code)
	}

	if code := command("connect", "other", "-n", namespace).wait(); code != 1 {
		t.Errorf("got exit code %d for an instance that does not exist", code)
	}

	connect := command("connect", "test", "-n", namespace)
	connect.until("Press Ctrl+C")

	if got := d.run(t, "context", "show"); !strings.HasPrefix(got, "loop-test-") {
		t.Errorf("got context %q", got)
	}

	d.pull(t, alpineImage)
	d.pull(t, nginxImage)

	// In a group, so that these are done before the connection is closed.
	t.Run("containers", func(t *testing.T) { testContainers(t, d) })

	if code := connect.interrupt(); code != 0 {
		t.Errorf("got exit code %d after Ctrl+C", code)
	}

	if got := d.run(t, "context", "ls", "--format", "{{.Name}} {{.Current}}"); got != "default true" {
		t.Errorf("got contexts %q", got)
	}

	// Everybody who reaches the daemon is root on the node.
	pod := start(t, nil, nil, "run", "-n", namespace, alpineImage, "--", "nc", "-z", "-w", "3", "loop-docker-test-0.loop-docker-test", "2375")

	if code := pod.wait(); code == 0 {
		t.Error("the daemon can be reached by other pods")
	}

	if code := command("delete", "test", "-n", namespace).wait(); code != 0 {
		t.Errorf("got exit code %d", code)
	}

	if code := command("delete", "test", "-n", namespace).wait(); code != 1 {
		t.Errorf("got exit code %d for an instance that is gone", code)
	}
}

func testContainers(t *testing.T, d docker) {
	t.Run("input", func(t *testing.T) {
		t.Parallel()

		if got, err := d.try("hello", "run", "-i", "--rm", alpineImage, "cat"); err != nil || got != "hello" {
			t.Errorf("got %q, %v", got, err)
		}
	})

	t.Run("exec", func(t *testing.T) {
		t.Parallel()

		name := d.container(t, alpineImage, "sleep", "100")

		if got, err := d.try("hello", "exec", "-i", name, "cat"); err != nil || got != "hello" {
			t.Errorf("got %q, %v", got, err)
		}
	})

	t.Run("one source at two targets", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "a"), "a\n")

		d.check(t, "a\na", "-v", dir+":/x:ro", "-v", dir+":/y", alpineImage, "cat", "/x/a", "/y/a")
	})

	t.Run("two sources at the same target", func(t *testing.T) {
		t.Parallel()

		for _, content := range []string{"a", "b"} {
			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "a"), content)

			d.check(t, content, "-v", dir+":/x", alpineImage, "cat", "/x/a")
		}
	})

	t.Run("directory next to and within another", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "a", "f"), "a\n")
		writeFile(t, filepath.Join(dir, "b", "f"), "b\n")

		d.check(t, "a\nb\nb", "-v", filepath.Join(dir, "a")+":/a", "-v", filepath.Join(dir, "b")+":/b", "-v", dir+":/all", alpineImage, "cat", "/a/f", "/b/f", "/all/b/f")
	})

	t.Run("single file", func(t *testing.T) {
		t.Parallel()

		file := filepath.Join(t.TempDir(), "config.yaml")
		writeFile(t, file, "key: value\n")

		d.check(t, "key: value", "-v", file+":/etc/config.yaml:ro", alpineImage, "cat", "/etc/config.yaml")
	})

	t.Run("mount option", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "a"), "a")

		d.check(t, "a", "--mount", "type=bind,source="+dir+",target=/x,readonly", alpineImage, "cat", "/x/a")
	})

	t.Run("write", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "log"), "one\n")

		d.check(t, "", "-v", dir+":/x", "-v", filepath.Join(dir, "new")+":/new", alpineImage, "sh", "-c", "echo two >> /x/log; echo three > /new/a")

		if got := readFile(t, filepath.Join(dir, "log")); got != "one\ntwo\n" {
			t.Errorf("got %q", got)
		}

		if got := readFile(t, filepath.Join(dir, "new", "a")); got != "three\n" {
			t.Errorf("got %q", got)
		}
	})

	t.Run("named volume", func(t *testing.T) {
		t.Parallel()

		volume := "test-" + rand.String(7)
		t.Cleanup(func() { d.try("", "volume", "rm", "-f", volume) })

		d.check(t, "", "-v", volume+":/x", alpineImage, "sh", "-c", "echo a > /x/a")
		d.check(t, "a", "-v", volume+":/x", alpineImage, "cat", "/x/a")
	})

	t.Run("docker socket", func(t *testing.T) {
		t.Parallel()

		d.check(t, "HTTP/1.0 200 OK", "-v", "/var/run/docker.sock:/var/run/docker.sock", alpineImage,
			"sh", "-c", `printf 'GET /_ping HTTP/1.0\r\n\r\n' | nc local:/var/run/docker.sock 2>/dev/null | head -1 | tr -d '\r' || true`)
	})

	t.Run("published port", func(t *testing.T) {
		t.Parallel()

		port := freePort(t)
		d.container(t, "-p", fmt.Sprintf("%d:80", port), nginxImage)

		checkWeb(t, fmt.Sprintf("127.0.0.1:%d", port))
	})

	t.Run("all ports", func(t *testing.T) {
		t.Parallel()

		name := d.container(t, "-P", nginxImage)

		checkWeb(t, d.run(t, "port", name, "80"))
	})

	t.Run("port in use", func(t *testing.T) {
		t.Parallel()

		l, err := listen()

		if err != nil {
			t.Fatal(err)
		}

		defer l.Close()

		go http.Serve(l, http.NotFoundHandler())

		if out, err := d.try("", "run", "--rm", "-p", fmt.Sprintf("%d:80", portOf(l)), nginxImage); err == nil || !strings.Contains(out, "in use") {
			t.Errorf("got %q, %v", out, err)
		}

		first := portOf(l)
		name := d.container(t, "-p", fmt.Sprintf("%d-%d:80", first, first+20), nginxImage)

		checkWeb(t, d.run(t, "port", name, "80"))
	})
}
