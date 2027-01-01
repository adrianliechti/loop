//go:build unix

package docker

import (
	"path/filepath"
	"slices"
	"syscall"
	"testing"
)

// Opening a pipe would block forever, and a socket cannot be opened.
func TestWriteTarballSpecialFiles(t *testing.T) {
	dir := files(t, "a")

	if err := syscall.Mkfifo(filepath.Join(dir, "pipe"), 0o644); err != nil {
		t.Skip(err)
	}

	if _, got := archive(t, dir, nil); !slices.Equal(got, []string{"a"}) {
		t.Errorf("got %v", got)
	}
}
