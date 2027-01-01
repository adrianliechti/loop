//go:build integration

package test

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func run(t *testing.T, stdin string, args ...string) *loop {
	t.Helper()

	return start(t, nil, strings.NewReader(stdin), append([]string{"run", "-n", namespace}, args...)...)
}

func TestRun(t *testing.T) {
	t.Run("output and exit code", func(t *testing.T) {
		t.Parallel()

		l := run(t, "", alpineImage, "--", "sh", "-c", "echo out; exit 7")

		if code := l.wait(); code != 7 {
			t.Errorf("got exit code %d", code)
		}

		if got := l.stdout.String(); got != "out\n" {
			t.Errorf("got %q", got)
		}
	})

	t.Run("separate streams", func(t *testing.T) {
		t.Parallel()

		l := run(t, "", alpineImage, "--", "sh", "-c", "sleep 3; echo out; echo err >&2")

		if code := l.wait(); code != 0 || l.stdout.String() != "out\n" || !strings.Contains(l.stderr.String(), "err\n") {
			t.Errorf("got %q, %q and exit code %d", l.stdout.String(), l.stderr.String(), code)
		}
	})

	t.Run("longer output", func(t *testing.T) {
		t.Parallel()

		l := run(t, "", alpineImage, "--", "sh", "-c", "seq 1 20000; sleep 2; seq 20001 40000")

		if code := l.wait(); code != 0 {
			t.Errorf("got exit code %d", code)
		}

		if got := strings.Fields(l.stdout.String()); len(got) != 40000 || got[39999] != "40000" {
			t.Errorf("got %d lines", len(got))
		}
	})

	// Some of it is printed while the program attaches to the container.
	t.Run("output from the start", func(t *testing.T) {
		t.Parallel()

		l := run(t, "", alpineImage, "--", "sh", "-c", "for i in $(seq 200); do echo $i; sleep 0.01; done; sleep 1; echo end")

		if code := l.wait(); code != 0 {
			t.Errorf("got exit code %d", code)
		}

		got := strings.Fields(l.stdout.String())

		if len(got) != 201 || got[200] != "end" {
			t.Fatalf("got %d lines: %v", len(got), got)
		}

		for i, line := range got[:200] {
			if line != strconv.Itoa(i+1) {
				t.Fatalf("got %s as line %d", line, i+1)
			}
		}
	})

	t.Run("input", func(t *testing.T) {
		t.Parallel()

		l := run(t, "hello", alpineImage, "--", "wc", "-c")

		if code := l.wait(); code != 0 || strings.TrimSpace(l.stdout.String()) != "5" {
			t.Errorf("got %q and exit code %d", l.stdout.String(), code)
		}
	})

	t.Run("missing image", func(t *testing.T) {
		t.Parallel()

		l := run(t, "", "registry.invalid/nope:1")

		if code := l.wait(); code != 1 || !strings.Contains(l.stderr.String(), "registry.invalid/nope:1") {
			t.Errorf("got exit code %d", code)
		}
	})

	t.Run("ports", func(t *testing.T) {
		t.Parallel()

		a, b := freePort(t), freePort(t)
		l := run(t, "", "-p", fmt.Sprintf("%d:80", a), "-p", fmt.Sprintf("%d:80", b), nginxImage)

		// The ports are open from the start, but nobody answers yet.
		checkWeb(t, fmt.Sprintf("127.0.0.1:%d", a))
		checkWeb(t, fmt.Sprintf("127.0.0.1:%d", b))
		checkHalfClose(t, fmt.Sprintf("127.0.0.1:%d", a))

		if code := l.interrupt(); code != 130 {
			t.Errorf("got exit code %d after Ctrl+C", code)
		}
	})

	t.Run("volumes", func(t *testing.T) {
		t.Parallel()

		app, modules := t.TempDir(), t.TempDir()

		writeFile(t, filepath.Join(app, "in.txt"), "hello\n")
		writeFile(t, filepath.Join(app, "log.txt"), "one\n")
		writeFile(t, filepath.Join(modules, "pkg", "cli.sh"), "echo cli\n")

		script := `
			set -e
			cat in.txt
			echo two >> log.txt
			mkdir -p out/sub && echo result > out/sub/a.txt && mv out/sub/a.txt out/b.txt && rmdir out/sub
			printf '#!/bin/sh\necho script\n' > s.sh && chmod +x s.sh && ./s.sh
			mkdir node_modules/.bin && ln -s ../pkg/cli.sh node_modules/.bin/cli && sh node_modules/.bin/cli
			rm node_modules/pkg/cli.sh
		`

		l := run(t, "", "-v", app+":/app", "-v", modules+":/app/node_modules", alpineImage, "--", "sh", "-c", "cd /app;"+script)

		if code := l.wait(); code != 0 || l.stdout.String() != "hello\nscript\ncli\n" {
			t.Errorf("got %q and exit code %d", l.stdout.String(), code)
		}

		if got := readFile(t, filepath.Join(app, "log.txt")); got != "one\ntwo\n" {
			t.Errorf("log contains %q", got)
		}

		if got := readFile(t, filepath.Join(app, "out", "b.txt")); got != "result\n" {
			t.Errorf("output contains %q", got)
		}

		if info, err := os.Stat(filepath.Join(app, "s.sh")); err != nil || runtime.GOOS != "windows" && info.Mode()&0o100 == 0 {
			t.Errorf("got %v, %v", info, err)
		}

		if _, err := os.Stat(filepath.Join(modules, "pkg", "cli.sh")); err == nil {
			t.Error("file was not deleted")
		}
	})

	t.Run("interrupt", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("programs cannot be interrupted")
		}

		t.Parallel()

		l := run(t, "", "-v", t.TempDir()+":/data", alpineImage, "--", "sh", "-c", "echo started; sleep 1000")
		l.until("started")

		if code := l.interrupt(); code != 130 {
			t.Errorf("got exit code %d", code)
		}
	})
}

// Runs after all of the above.
func TestRunCleanup(t *testing.T) {
	checkNoPods(t, "loop-run-")
}

func TestTunnel(t *testing.T) {
	t.Run("jump pod", func(t *testing.T) {
		t.Parallel()

		a, b := freePort(t), freePort(t)

		l := start(t, nil, nil, "tunnel", "-n", namespace, fmt.Sprintf("%d:web:8080", a), fmt.Sprintf("%d:web-0.nodes:80", b))
		l.until("Press Ctrl+C")

		checkWeb(t, fmt.Sprintf("127.0.0.1:%d", a))
		checkWeb(t, fmt.Sprintf("127.0.0.1:%d", b))
		checkHalfClose(t, fmt.Sprintf("127.0.0.1:%d", a))

		if code := l.interrupt(); code != 0 {
			t.Errorf("got exit code %d after Ctrl+C", code)
		}

		checkNoPods(t, "loop-tunnel-")
	})

	t.Run("existing pod", func(t *testing.T) {
		t.Parallel()

		port := freePort(t)

		l := start(t, nil, nil, "tunnel", "-n", namespace, "--pod", "web-0", fmt.Sprintf("%d:web:8080", port))
		l.until("Press Ctrl+C")

		checkWeb(t, fmt.Sprintf("127.0.0.1:%d", port))

		if code := l.interrupt(); code != 0 {
			t.Errorf("got exit code %d after Ctrl+C", code)
		}
	})

	t.Run("port in use", func(t *testing.T) {
		t.Parallel()

		l, err := listen()

		if err != nil {
			t.Fatal(err)
		}

		defer l.Close()

		if code := start(t, nil, nil, "tunnel", "-n", namespace, fmt.Sprintf("%d:web:8080", portOf(l))).wait(); code != 1 {
			t.Errorf("got exit code %d", code)
		}
	})
}

func TestBuild(t *testing.T) {
	dir := t.TempDir()

	writeFile(t, filepath.Join(dir, ".dockerignore"), "*.md\n!README.md\n")
	writeFile(t, filepath.Join(dir, "README.md"), "")
	writeFile(t, filepath.Join(dir, "Dockerfile"), "FROM scratch\nCOPY README.md /\n")
	writeFile(t, filepath.Join(dir, "deploy", "Dockerfile.bad"), "FROM scratch\nCOPY missing /\n")
	writeFile(t, filepath.Join(dir, "other.md"), "")

	registry := "registry." + namespace + ".svc:5000"

	build := func(tag, password string, args ...string) *loop {
		return start(t, []string{"LOOP_REGISTRY_USERNAME=user", "LOOP_REGISTRY_PASSWORD=" + password}, nil, append([]string{"build", "-n", namespace, "--insecure", "--image", registry + "/app:" + tag}, args...)...)
	}

	good := build("1", "secret", dir)
	bad := build("2", "secret", "-f", "deploy/Dockerfile.bad", dir)
	denied := build("3", "wrong", dir)

	if code := good.wait(); code != 0 {
		t.Errorf("got exit code %d", code)
	}

	if code := bad.wait(); code == 0 {
		t.Error("no error for a build that fails")
	}

	if code := denied.wait(); code == 0 {
		t.Error("no error for a wrong password")
	}

	port := freePort(t)

	l := start(t, nil, nil, "tunnel", "-n", namespace, fmt.Sprintf("%d:registry:5000", port))
	l.until("Press Ctrl+C")

	if got, err := get(fmt.Sprintf("http://user:secret@127.0.0.1:%d/v2/app/tags/list", port)); err != nil || strings.TrimSpace(got) != `{"name":"app","tags":["1"]}` {
		t.Errorf("got %q, %v", got, err)
	}

	l.interrupt()
	checkNoPods(t, "loop-build-")
}
