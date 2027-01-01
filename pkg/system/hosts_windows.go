package system

import (
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

func hostsPath() (string, error) {
	dir, err := windows.GetSystemDirectory()

	if err != nil {
		return "", err
	}

	return filepath.Join(dir, "drivers", "etc", "hosts"), nil
}

// lockFile waits until no other process, and nobody else in this one, has
// locked the file.
//
// Locks are mandatory on Windows: nobody can read the locked part of a file,
// and that includes the DNS client, which reloads the hosts file the moment it
// changes. So this locks a byte far beyond its end.
func lockFile(f *os.File) error {
	position := &windows.Overlapped{OffsetHigh: 1 << 30}

	return windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, position)
}

// fileInUse reports whether another program got in the way, which is a matter
// of time.
func fileInUse(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) ||
		errors.Is(err, windows.ERROR_LOCK_VIOLATION) ||
		errors.Is(err, windows.ERROR_ACCESS_DENIED)
}
