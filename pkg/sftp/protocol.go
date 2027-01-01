package sftp

import (
	"encoding/binary"
	"errors"
)

// Packet types, status codes and flags of version 3 of the protocol, as
// described in draft-ietf-secsh-filexfer-02.
const (
	typeInit     = 1
	typeVersion  = 2
	typeOpen     = 3
	typeClose    = 4
	typeRead     = 5
	typeWrite    = 6
	typeLstat    = 7
	typeFstat    = 8
	typeSetstat  = 9
	typeFsetstat = 10
	typeOpendir  = 11
	typeReaddir  = 12
	typeRemove   = 13
	typeMkdir    = 14
	typeRmdir    = 15
	typeRealpath = 16
	typeStat     = 17
	typeRename   = 18
	typeReadlink = 19
	typeSymlink  = 20
	typeExtended = 200

	typeStatus = 101
	typeHandle = 102
	typeData   = 103
	typeName   = 104
	typeAttrs  = 105

	statusOK               = 0
	statusEOF              = 1
	statusNoSuchFile       = 2
	statusPermissionDenied = 3
	statusFailure          = 4
	statusUnsupported      = 8

	openRead   = 0x01
	openWrite  = 0x02
	openCreate = 0x08
	openTrunc  = 0x10
	openExcl   = 0x20

	attrSize        = 0x01
	attrOwner       = 0x02
	attrPermissions = 0x04
	attrTimes       = 0x08
	attrExtended    = 0x80000000

	// Extensions of OpenSSH
	extPosixRename = "posix-rename@openssh.com"
	extHardlink    = "hardlink@openssh.com"
	extFsync       = "fsync@openssh.com"
)

// File types in the mode of a file
const (
	modeSocket     = 0o140000
	modeSymlink    = 0o120000
	modeRegular    = 0o100000
	modeBlock      = 0o060000
	modeDirectory  = 0o040000
	modeCharacter  = 0o020000
	modeFIFO       = 0o010000
	modeSetuid     = 0o4000
	modeSetgid     = 0o2000
	modeSticky     = 0o1000
	modePermission = 0o777
)

var errMalformed = errors.New("malformed packet")

// reader takes fields off a packet. After an error it only returns zero values,
// so that the error has to be checked just once.
type reader struct {
	data []byte
	err  error
}

func (r *reader) take(n uint32) []byte {
	if r.err != nil || uint64(len(r.data)) < uint64(n) {
		r.err = errMalformed
		r.data = nil

		return nil
	}

	result := r.data[:n]
	r.data = r.data[n:]

	return result
}

func (r *reader) uint32() uint32 {
	if b := r.take(4); b != nil {
		return binary.BigEndian.Uint32(b)
	}

	return 0
}

func (r *reader) uint64() uint64 {
	if b := r.take(8); b != nil {
		return binary.BigEndian.Uint64(b)
	}

	return 0
}

func (r *reader) bytes() []byte {
	return r.take(r.uint32())
}

func (r *reader) string() string {
	return string(r.bytes())
}

// attributes are those fields of a file that a request sets.
type attributes struct {
	flags uint32

	size     uint64
	uid, gid uint32
	mode     uint32

	atime, mtime uint32
}

func (r *reader) attributes() attributes {
	a := attributes{flags: r.uint32()}

	if a.flags&attrSize != 0 {
		a.size = r.uint64()
	}

	if a.flags&attrOwner != 0 {
		a.uid = r.uint32()
		a.gid = r.uint32()
	}

	if a.flags&attrPermissions != 0 {
		a.mode = r.uint32()
	}

	if a.flags&attrTimes != 0 {
		a.atime = r.uint32()
		a.mtime = r.uint32()
	}

	if a.flags&attrExtended != 0 {
		for n := r.uint32(); n > 0 && r.err == nil; n-- {
			r.bytes()
			r.bytes()
		}
	}

	return a
}

func appendString(b []byte, s string) []byte {
	b = binary.BigEndian.AppendUint32(b, uint32(len(s)))

	return append(b, s...)
}
