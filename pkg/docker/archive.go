package docker

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

type TarballOptions struct {
	UID *int
	GID *int

	// Ignore leaves out files, such as those listed in a .dockerignore.
	Ignore *IgnoreMatcher

	// Keep lists slash-separated paths to include even if they are ignored.
	Keep []string
}

// WriteTarball archives the contents of root. Sockets, pipes and devices are
// left out.
func WriteTarball(w io.Writer, root string, options *TarballOptions) error {
	if options == nil {
		options = new(TarballOptions)
	}

	t := &tarball{
		Writer: tar.NewWriter(w),

		root:    root,
		options: options,

		dirs: map[string]struct{}{".": {}},
	}

	if err := filepath.WalkDir(root, t.visit); err != nil {
		return err
	}

	// Close writes the trailing blocks that mark the end of the archive; a
	// failure here means the consumer would see a truncated stream.
	return t.Close()
}

type tarball struct {
	*tar.Writer

	root    string
	options *TarballOptions

	// dirs holds the directories written so far.
	dirs map[string]struct{}
}

func (t *tarball) visit(name string, d fs.DirEntry, err error) error {
	if err != nil {
		return err
	}

	rel, err := filepath.Rel(t.root, name)

	if err != nil {
		return err
	}

	if rel == "." {
		return nil
	}

	rel = filepath.ToSlash(rel)

	if t.ignored(rel) {
		if d.IsDir() && !t.keepsBelow(rel) {
			return fs.SkipDir
		}

		return nil
	}

	return t.write(rel)
}

func (t *tarball) ignored(rel string) bool {
	return t.options.Ignore != nil && t.options.Ignore.Match(rel) && !slices.Contains(t.options.Keep, rel)
}

// keepsBelow reports whether an ignored directory may contain files to keep.
func (t *tarball) keepsBelow(rel string) bool {
	if t.options.Ignore.exceptions {
		return true
	}

	return slices.ContainsFunc(t.options.Keep, func(name string) bool {
		return strings.HasPrefix(name, rel+"/")
	})
}

func (t *tarball) write(rel string) error {
	if _, ok := t.dirs[rel]; ok {
		return nil
	}

	// The parents of a file kept from an ignored directory are not in the
	// archive yet. Without them they would be extracted with default modes.
	if err := t.write(path.Dir(rel)); err != nil {
		return err
	}

	name := filepath.Join(t.root, filepath.FromSlash(rel))

	info, err := os.Lstat(name)

	if err != nil {
		return err
	}

	var link string

	switch info.Mode().Type() {
	case 0, fs.ModeDir:

	case fs.ModeSymlink:
		target, err := os.Readlink(name)

		if err != nil {
			return err
		}

		link = filepath.ToSlash(target)

	default:
		// Has no content to copy; opening a pipe would even block forever.
		return nil
	}

	hdr, err := tar.FileInfoHeader(info, link)

	if err != nil {
		return err
	}

	hdr.Name = rel

	// Windows does not know which files are executable. Like Docker, assume that
	// all of them are, or no script of the image would run.
	if runtime.GOOS == "windows" {
		hdr.Mode = 0o755
	}

	if t.options.UID != nil {
		hdr.Uid = *t.options.UID
	}

	if t.options.GID != nil {
		hdr.Gid = *t.options.GID
	}

	if info.IsDir() {
		t.dirs[rel] = struct{}{}
	}

	if !info.Mode().IsRegular() {
		return t.WriteHeader(hdr)
	}

	// Open before writing the header, which could not be taken back.
	f, err := os.Open(name)

	if err != nil {
		return err
	}

	defer f.Close()

	if err := t.WriteHeader(hdr); err != nil {
		return err
	}

	// A file that is written to meanwhile, like a log, is cut at the size that
	// the header announced.
	if _, err := io.CopyN(t, f, hdr.Size); err != nil {
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("%s: file shrank while reading it", rel)
		}

		return err
	}

	return nil
}
