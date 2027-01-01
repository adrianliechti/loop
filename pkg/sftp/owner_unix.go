//go:build unix

package sftp

import (
	"io/fs"
	"syscall"
)

func owner(info fs.FileInfo) (uid, gid uint32, ok bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)

	if !ok {
		return 0, 0, false
	}

	return stat.Uid, stat.Gid, true
}
