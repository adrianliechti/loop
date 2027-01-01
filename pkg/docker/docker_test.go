package docker

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestParseReference(t *testing.T) {
	for name, want := range map[string]Reference{
		"alpine":                       {"index.docker.io", "library/alpine", "latest"},
		"alpine:3.20":                  {"index.docker.io", "library/alpine", "3.20"},
		"docker.io/alpine":             {"index.docker.io", "library/alpine", "latest"},
		"index.docker.io/me/app:1":     {"index.docker.io", "me/app", "1"},
		"me/app":                       {"index.docker.io", "me/app", "latest"},
		"ghcr.io/me/app:v1":            {"ghcr.io", "me/app", "v1"},
		"localhost/app":                {"localhost", "app", "latest"},
		"localhost:5000/app":           {"localhost:5000", "app", "latest"},
		"registry:5000/team/app/sub:1": {"registry:5000", "team/app/sub", "1"},
		"10.0.0.1:5000/app":            {"10.0.0.1:5000", "app", "latest"},
		"[::1]:5000/app:x":             {"[::1]:5000", "app", "x"},
		"me/a_b.c--d__e":               {"index.docker.io", "me/a_b.c--d__e", "latest"},
		"ghcr.io/app:" + strings.Repeat("x", 128): {"ghcr.io", "app", strings.Repeat("x", 128)},
	} {
		if got, err := ParseReference(name); err != nil || got != want {
			t.Errorf("ParseReference(%q) = %+v, %v; want %+v", name, got, err, want)
		}
	}

	for _, name := range []string{
		"", ":", "/", "App", "me/App", "app:", "app:a b", "app:-x", "app:a:b", "ghcr.io/", "ghcr.io//app",
		"https://ghcr.io/app", "-bad.io/app", "app@sha256:" + strings.Repeat("0", 64),
		"ghcr.io/app:" + strings.Repeat("x", 129), "me/" + strings.Repeat("x", 256),
	} {
		if got, err := ParseReference(name); err == nil {
			t.Errorf("ParseReference(%q) = %+v, want an error", name, got)
		}
	}
}

func TestIgnore(t *testing.T) {
	tests := []struct {
		name string

		patterns string

		ignored []string
		kept    []string
	}{
		{"empty", "", nil, []string{"a", "a/b"}},
		{"comments and blanks", "# a\n\n   \n #b", []string{"#b"}, []string{"a", "# a"}},
		{"byte order mark", "\ufeffa", []string{"a"}, nil},
		{"windows line endings", "a\r\nb\r\n", []string{"a", "b"}, nil},

		// Unlike in .gitignore, a name only matches at the top.
		{"name", "node_modules", []string{"node_modules", "node_modules/x/y"}, []string{"app/node_modules", "node_modules2"}},
		{"slashes", "/a/\nb//c/./d\ne/../f", []string{"a", "a/x", "b/c/d", "f"}, []string{"e"}},
		{"everything but the root", "/\n.", nil, []string{"a"}},

		{"star", "*.log", []string{"a.log", ".log"}, []string{"a/b.log", "a.log2"}},
		{"star in directory", "*/temp*", []string{"a/temp", "a/temporary.txt", "a/temp/b"}, []string{"temp", "a/b/temp"}},
		{"question mark", "a?", []string{"ab", "ab/c"}, []string{"a", "abc", "a/b"}},
		{"class", "[a-c]1\n[^x]2", []string{"a1", "c1", "y2"}, []string{"d1", "x2"}},
		{"double star", "**/*.go", []string{"a.go", "a/b.go", "a/b/c.go"}, []string{"a.got"}},
		{"double star inside", "a/**/b", []string{"a/b", "a/x/b", "a/x/y/b", "a/x/b/c"}, []string{"b", "a/xb"}},
		{"double star at the end", "a/**", []string{"a/b", "a/b/c"}, []string{"b"}},
		{"special characters", "a.b+(c)$", []string{"a.b+(c)$"}, []string{"aXb+(c)$"}},
		{"escape", `a\*b`, []string{"a*b"}, []string{"axb"}},

		{"exception", "*\n!src\n!*.md", []string{"a", "docs/a"}, []string{"src", "src/a/b", "README.md"}},
		{"the last one wins", "*.md\n!README.md\nREADME*", []string{"README.md", "a.md"}, nil},
		{"exception below", "docs\n!docs/keep", []string{"docs/a", "docs"}, []string{"docs/keep", "docs/keep/a"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, err := ParseIgnore(strings.NewReader(tt.patterns))

			if err != nil {
				t.Fatal(err)
			}

			for _, name := range tt.ignored {
				if !m.Match(name) {
					t.Errorf("%q is not ignored", name)
				}
			}

			for _, name := range tt.kept {
				if m.Match(name) {
					t.Errorf("%q is ignored", name)
				}
			}
		})
	}

	for _, patterns := range []string{"[a", "a[", "[]", "[z-a]"} {
		if _, err := ParseIgnore(strings.NewReader(patterns)); err == nil {
			t.Errorf("no error for %q", patterns)
		}
	}
}

// files creates a directory with files, or directories if the name ends with
// a slash.
func files(t *testing.T, names ...string) string {
	t.Helper()

	dir := t.TempDir()

	for _, name := range names {
		file := filepath.Join(dir, filepath.FromSlash(name))

		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}

		if strings.HasSuffix(name, "/") {
			if err := os.MkdirAll(file, 0o755); err != nil {
				t.Fatal(err)
			}

			continue
		}

		if err := os.WriteFile(file, []byte("content of "+name), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	return dir
}

// archive returns the entries of a tarball by name, and their order.
func archive(t *testing.T, dir string, options *TarballOptions) (map[string]*tar.Header, []string) {
	t.Helper()

	var buf bytes.Buffer

	if err := WriteTarball(&buf, dir, options); err != nil {
		t.Fatal(err)
	}

	headers := make(map[string]*tar.Header)

	var order []string

	for r := tar.NewReader(&buf); ; {
		hdr, err := r.Next()

		if errors.Is(err, io.EOF) {
			return headers, order
		}

		if err != nil {
			t.Fatal(err)
		}

		if hdr.Typeflag == tar.TypeReg {
			if data, err := io.ReadAll(r); err != nil || string(data) != "content of "+hdr.Name {
				t.Errorf("%s contains %q, %v", hdr.Name, data, err)
			}
		}

		name := strings.TrimSuffix(hdr.Name, "/")

		headers[name] = hdr
		order = append(order, name)
	}
}

func TestWriteTarball(t *testing.T) {
	dir := files(t, "Dockerfile", "src/main.go", "src/lib/a.go", "empty/")

	if err := os.Chmod(filepath.Join(dir, "Dockerfile"), 0o755); err != nil {
		t.Fatal(err)
	}

	headers, order := archive(t, dir, &TarballOptions{UID: new(1000), GID: new(2000)})

	want := []string{"Dockerfile", "empty", "src", "src/lib", "src/lib/a.go", "src/main.go"}

	if !slices.Equal(order, want) {
		t.Errorf("got %v, want %v", order, want)
	}

	for name, hdr := range headers {
		if hdr.Uid != 1000 || hdr.Gid != 2000 {
			t.Errorf("%s belongs to %d:%d", name, hdr.Uid, hdr.Gid)
		}
	}

	if got := headers["Dockerfile"].Mode & 0o777; got != 0o755 {
		t.Errorf("mode is %o", got)
	}

	if runtime.GOOS != "windows" {
		if got := headers["src/main.go"].Mode & 0o777; got != 0o644 {
			t.Errorf("mode is %o", got)
		}
	}
}

func TestWriteTarballIgnore(t *testing.T) {
	dir := files(t, "Dockerfile", ".dockerignore", "main.go", "docs/a.md", "docs/keep/b.md", "node_modules/x/index.js", "deploy/prod/Dockerfile", "deploy/secret")

	for _, tt := range []struct {
		name string

		patterns string
		keep     []string

		want []string
	}{
		{"nothing", "", nil, []string{".dockerignore", "Dockerfile", "deploy", "deploy/prod", "deploy/prod/Dockerfile", "deploy/secret", "docs", "docs/a.md", "docs/keep", "docs/keep/b.md", "main.go", "node_modules", "node_modules/x", "node_modules/x/index.js"}},
		{"everything", "*", nil, nil},

		// The builder needs these, no matter what the patterns say. Parents
		// have to come first.
		{"everything but the Dockerfile", "*", []string{"deploy/prod/Dockerfile"}, []string{"deploy", "deploy/prod", "deploy/prod/Dockerfile"}},
		{"exception below an ignored directory", "*\n!docs/keep", nil, []string{"docs", "docs/keep", "docs/keep/b.md"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ignore, err := ParseIgnore(strings.NewReader(tt.patterns))

			if err != nil {
				t.Fatal(err)
			}

			if _, got := archive(t, dir, &TarballOptions{Ignore: ignore, Keep: tt.keep}); !slices.Equal(got, tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestWriteTarballSymlinks(t *testing.T) {
	dir := files(t, "bin/", "lib/cli.js")

	links := map[string]string{"bin/cli": "../lib/cli.js", "broken": "missing", "dir": "lib"}

	for name, target := range links {
		if err := os.Symlink(filepath.FromSlash(target), filepath.Join(dir, filepath.FromSlash(name))); err != nil {
			t.Skip(err)
		}
	}

	headers, _ := archive(t, dir, nil)

	for name, target := range links {
		if hdr := headers[name]; hdr == nil || hdr.Typeflag != tar.TypeSymlink || hdr.Linkname != target {
			t.Errorf("%s: got %+v, want a link to %s", name, hdr, target)
		}
	}

	// A link to a directory is not followed.
	if _, ok := headers["dir/cli.js"]; ok {
		t.Errorf("got %v", slices.Sorted(maps.Keys(headers)))
	}
}

func TestWriteTarballMissing(t *testing.T) {
	if err := WriteTarball(io.Discard, filepath.Join(t.TempDir(), "missing"), nil); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("got %v", err)
	}
}
