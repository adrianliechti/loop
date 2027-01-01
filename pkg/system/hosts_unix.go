//go:build unix

package system

import (
	"errors"
	"os"
	"syscall"
)

func hostsPath() (string, error) {
	return "/etc/hosts", nil
}

// lockFile waits until no other process, and nobody else in this one, has
// locked the file. Programs that do not ask for a lock are not affected.
func lockFile(f *os.File) error {
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX)

		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

func fileInUse(error) bool {
	return false
}
