package run

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/adrianliechti/loop/pkg/remote/run"
)

func TestParsePorts(t *testing.T) {
	got, err := parsePorts([]string{"8080:80", "1:65535"})

	if want := []run.Port{{Source: 8080, Target: 80}, {Source: 1, Target: 65535}}; err != nil || !slices.Equal(got, want) {
		t.Errorf("got %v, %v", got, err)
	}

	for _, port := range []string{"", "80", "80:", ":80", "a:80", "80:a", "0:80", "80:0", "65536:80", "80:65536", "-1:80", "127.0.0.1:80:80"} {
		if got, err := parsePorts([]string{port}); err == nil {
			t.Errorf("got %v for %q", got, port)
		}
	}
}

func TestParseVolumes(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	wd, _ := filepath.Abs(".")

	for volume, want := range map[string]run.Volume{
		dir + ":/app":     {Source: dir, Target: "/app"},
		".:/app/":         {Source: wd, Target: "/app"},
		"src/a:/app/../b": {Source: filepath.Join(wd, "src", "a"), Target: "/b"},
	} {
		if got, err := parseVolumes([]string{volume}); err != nil || len(got) != 1 || got[0] != want {
			t.Errorf("got %v, %v for %q; want %v", got, err, volume, want)
		}
	}

	for _, volume := range []string{"", "/app", ":/app", "src:", "src:app", "src:/", "src:/a/.."} {
		if got, err := parseVolumes([]string{volume}); err == nil {
			t.Errorf("got %v for %q", got, volume)
		}
	}
}
