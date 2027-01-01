//go:build !unix

package sftp

import "io/fs"

func owner(fs.FileInfo) (uid, gid uint32, ok bool) {
	return 0, 0, false
}
