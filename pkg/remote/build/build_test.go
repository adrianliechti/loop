package build

import (
	"archive/tar"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/adrianliechti/loop/internal/kubetest"
	"github.com/adrianliechti/loop/pkg/docker"

	corev1 "k8s.io/api/core/v1"
)

func TestImage(t *testing.T) {
	for name, want := range map[string]string{
		"alpine":             "library/alpine:latest",
		"me/app:1":           "me/app:1",
		"docker.io/me/app:1": "me/app:1",
		"ghcr.io/me/app":     "ghcr.io/me/app:latest",
		"registry:5000/a:b":  "registry:5000/a:b",
	} {
		image, err := ParseImage(name)

		if err != nil {
			t.Fatal(err)
		}

		if got := image.String(); got != want {
			t.Errorf("got %q for %q, want %q", got, name, want)
		}
	}

	if _, err := ParseImage("Not Valid"); err == nil {
		t.Error("no error for an invalid image")
	}
}

func TestParsePath(t *testing.T) {
	t.Chdir(t.TempDir())

	wd, _ := os.Getwd()

	for path, want := range map[string]string{"": wd, ".": wd, "a": filepath.Join(wd, "a"), "a/..": wd} {
		if got, err := ParsePath(path); err != nil || got != want {
			t.Errorf("got %q, %v for %q; want %q", got, err, path, want)
		}
	}
}

// builder records what the builder is told to do.
type builder struct {
	*kubetest.Client

	files  []string
	config string
	args   []string

	// fail has the results by the first word of the command.
	fail error
}

func newBuilder(t *testing.T) *builder {
	b := &builder{Client: kubetest.New()}

	b.Exec = func(container string, command []string, stdin io.Reader, stdout, stderr io.Writer) error {
		if b.fail != nil {
			return b.fail
		}

		switch script := strings.Join(command, " "); {
		case command[0] == "buildctl":
			b.args = command

		case strings.Contains(script, "tar x"):
			for r := tar.NewReader(stdin); ; {
				hdr, err := r.Next()

				if errors.Is(err, io.EOF) {
					return nil
				}

				if err != nil {
					return err
				}

				b.files = append(b.files, strings.TrimSuffix(hdr.Name, "/"))
			}

		case strings.Contains(script, "config.json"):
			data, _ := io.ReadAll(stdin)
			b.config = string(data)

			// Or busybox would cut the file off, see CreateFileInPod.
			if !strings.HasSuffix(script, "; exit $?") {
				t.Errorf("shell does not outlive cat: %s", script)
			}
		}

		return nil
	}

	return b
}

// project creates a directory with files.
func project(t *testing.T, files map[string]string) string {
	t.Helper()

	dir := t.TempDir()

	for name, content := range files {
		file := filepath.Join(dir, filepath.FromSlash(name))

		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	return dir
}

func TestRun(t *testing.T) {
	dir := project(t, map[string]string{
		"Dockerfile":                         "FROM scratch",
		".dockerignore":                      "node_modules\n*.md",
		"main.go":                            "",
		"README.md":                          "",
		"node_modules/a/index.js":            "",
		"deploy/Dockerfile.dev":              "FROM scratch",
		"deploy/Dockerfile.dev.dockerignore": "*\n!main.go",
	})

	for _, tt := range []struct {
		name string
		file string

		files []string

		dockerfile, filename string
	}{
		{"default", "", []string{".dockerignore", "Dockerfile", "deploy", "deploy/Dockerfile.dev", "deploy/Dockerfile.dev.dockerignore", "main.go"}, "", "Dockerfile"},
		{"with its own ignore file", "deploy/Dockerfile.dev", []string{"deploy", "deploy/Dockerfile.dev", "deploy/Dockerfile.dev.dockerignore", "main.go"}, "/deploy", "Dockerfile.dev"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b := newBuilder(t)

			image, _ := ParseImage("registry:5000/me/app:1")
			image.Insecure = true

			if err := Run(t.Context(), b, image, dir, tt.file, &RunOptions{Stdout: io.Discard, Stderr: io.Discard}); err != nil {
				t.Fatal(err)
			}

			if !slices.Equal(b.files, tt.files) {
				t.Errorf("got files %v, want %v", b.files, tt.files)
			}

			// Names and values of the options
			options := make(map[string]string)

			for i := 2; i+1 < len(b.args); i += 2 {
				name, value, ok := strings.Cut(b.args[i+1], "=")

				if b.args[i] == "--output" || !ok {
					name, value = b.args[i], b.args[i+1]
				}

				options[name] = value
			}

			if options["--output"] != "type=image,push=true,name=registry:5000/me/app:1,registry.insecure=true" {
				t.Errorf("got output %q", options["--output"])
			}

			if options["context"] == "" || options["dockerfile"] != options["context"]+tt.dockerfile || options["filename"] != tt.filename {
				t.Errorf("got options %v", options)
			}

			if b.config != "" {
				t.Errorf("got credentials %q", b.config)
			}

			if got := b.PodNames(); len(got) != 0 {
				t.Errorf("%v was left behind", got)
			}
		})
	}
}

func TestRunCredentials(t *testing.T) {
	dir := project(t, map[string]string{"Dockerfile": ""})

	for name, registry := range map[string]string{"ghcr.io/me/app": "ghcr.io", "me/app": "https://index.docker.io/v1/"} {
		b := newBuilder(t)

		image, _ := ParseImage(name)
		image.Username, image.Password = "me", "secret"

		others := map[string]docker.AuthConfig{"other.io": {Username: "x"}}

		if err := Run(t.Context(), b, image, dir, "", &RunOptions{AuthConfigs: others}); err != nil {
			t.Fatal(err)
		}

		var config docker.ConfigFile

		if err := json.Unmarshal([]byte(b.config), &config); err != nil {
			t.Fatal(err)
		}

		if got := config.AuthConfigs[registry]; got.Username != "me" || got.Password != "secret" || got.Auth != "bWU6c2VjcmV0" {
			t.Errorf("got %v for %s", config, name)
		}

		if config.AuthConfigs["other.io"].Username != "x" {
			t.Error("the credentials for another registry are missing")
		}

		if len(others) != 1 {
			t.Error("the credentials of the caller were changed")
		}

		// They would show up in the list of processes.
		if strings.Contains(strings.Join(b.args, " "), "secret") {
			t.Errorf("the password is in %v", b.args)
		}
	}
}

// Mistakes have to be reported before there is a pod.
func TestRunInvalid(t *testing.T) {
	dir := project(t, map[string]string{"Dockerfile": "", "sub/a": "", "bad/Dockerfile": "", "bad/.dockerignore": "[a"})

	for name, tt := range map[string]struct{ dir, file string }{
		"missing directory":     {filepath.Join(dir, "missing"), ""},
		"file as directory":     {filepath.Join(dir, "Dockerfile"), ""},
		"missing dockerfile":    {filepath.Join(dir, "sub"), ""},
		"dockerfile outside":    {filepath.Join(dir, "sub"), "../Dockerfile"},
		"dockerfile by path":    {dir, "/Dockerfile"},
		"invalid .dockerignore": {filepath.Join(dir, "bad"), ""},
	} {
		b := newBuilder(t)

		b.Start = func(*corev1.Pod) error {
			t.Errorf("%s: a pod was created", name)
			return errors.New("unexpected")
		}

		if err := Run(t.Context(), b, Image{Name: "a"}, tt.dir, tt.file, nil); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestRunFailure(t *testing.T) {
	dir := project(t, map[string]string{"Dockerfile": ""})

	b := newBuilder(t)
	b.fail = errors.New("no")

	if err := Run(t.Context(), b, Image{Name: "a"}, dir, "", nil); !errors.Is(err, b.fail) {
		t.Errorf("got %v", err)
	}

	if got := b.PodNames(); len(got) != 0 {
		t.Errorf("%v was left behind", got)
	}
}

// The reason is the file, and not that tar got an incomplete archive.
func TestRunUnreadableFile(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("permissions do not apply")
	}

	dir := project(t, map[string]string{"Dockerfile": "", "secret": ""})

	if err := os.Chmod(filepath.Join(dir, "secret"), 0); err != nil {
		t.Fatal(err)
	}

	if err := Run(t.Context(), newBuilder(t), Image{Name: "a"}, dir, "", nil); !errors.Is(err, os.ErrPermission) {
		t.Errorf("got %v", err)
	}
}

// The profile moved from an annotation to a field in 1.30.
func TestTemplatePodVersions(t *testing.T) {
	for version, field := range map[string]bool{"v1.29.9": false, "v1.30.0": true, "v1.30.1-gke.100": true, "v1.37.0": true} {
		client := kubetest.New()
		client.ServerVersion = version

		p := templatePod(t.Context(), client, &RunOptions{})

		if got := p.Spec.Containers[0].SecurityContext.AppArmorProfile != nil; got != field || (len(p.Annotations) == 0) != field {
			t.Errorf("%s: got field %v and annotations %v", version, got, p.Annotations)
		}
	}
}
