// Package sftp serves a local directory to sshfs.
//
// It implements version 3 of the protocol with the extensions of OpenSSH that
// sshfs makes use of.
package sftp

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"time"
)

const (
	// maxPacket bounds the size of a request. Clients use up to 256 KiB.
	maxPacket = 1 << 20

	// maxRead bounds how much a client gets at once, no matter what it asks for.
	maxRead = 256 << 10

	// maxListing is the size at which a part of a directory listing is sent.
	// sshfs rejects packets of more than 128 KiB.
	maxListing = 64 << 10
)

// Serve handles the requests of a client until it disconnects.
//
// Everything goes through root, so that neither ".." nor symbolic links lead
// out of it. Requests are processed one after the other: clients send several
// writes, or a write and a rename, without waiting for the response to the
// first, and rely on their order.
func Serve(conn io.ReadWriter, root *os.Root) error {
	s := &server{
		root: root,

		r: bufio.NewReaderSize(conn, 64<<10),
		w: bufio.NewWriterSize(conn, 64<<10),

		handles: make(map[string]*handle),
	}

	defer s.closeHandles()

	for {
		packet, err := s.read()

		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}

			return err
		}

		s.respond(packet)

		if err := s.write(); err != nil {
			return err
		}
	}
}

type server struct {
	root *os.Root

	r *bufio.Reader
	w *bufio.Writer

	// in and out are reused from one packet to the next.
	in  []byte
	out []byte

	handles    map[string]*handle
	lastHandle uint64
}

// handle is an open file or directory.
type handle struct {
	*os.File

	name string

	// Entries of a directory that did not fit into the last response
	entries []fs.DirEntry
}

func (s *server) closeHandles() {
	for _, h := range s.handles {
		h.Close()
	}
}

func (s *server) read() ([]byte, error) {
	var header [4]byte

	if _, err := io.ReadFull(s.r, header[:]); err != nil {
		return nil, err
	}

	size := binary.BigEndian.Uint32(header[:])

	if size == 0 || size > maxPacket {
		return nil, fmt.Errorf("invalid packet size %d", size)
	}

	if uint32(cap(s.in)) < size {
		s.in = make([]byte, size)
	}

	s.in = s.in[:size]

	if _, err := io.ReadFull(s.r, s.in); err != nil {
		return nil, io.ErrUnexpectedEOF
	}

	return s.in, nil
}

// write sends the response in s.out. It is held back while there are further
// requests to answer, which saves encrypting lots of tiny packets.
func (s *server) write() error {
	if _, err := s.w.Write(binary.BigEndian.AppendUint32(nil, uint32(len(s.out)))); err != nil {
		return err
	}

	if _, err := s.w.Write(s.out); err != nil {
		return err
	}

	if s.pending() {
		return nil
	}

	return s.w.Flush()
}

// pending reports whether a complete request has been received already.
func (s *server) pending() bool {
	if s.r.Buffered() < 4 {
		return false
	}

	header, _ := s.r.Peek(4)

	return uint64(s.r.Buffered()) >= 4+uint64(binary.BigEndian.Uint32(header))
}

// respond processes a request and puts the response into s.out.
func (s *server) respond(packet []byte) {
	r := &reader{data: packet[1:]}

	if packet[0] == typeInit {
		s.out = append(s.out[:0], typeVersion)
		s.out = binary.BigEndian.AppendUint32(s.out, 3)

		for _, ext := range []string{extPosixRename, extHardlink, extFsync} {
			s.out = appendString(s.out, ext)
			s.out = appendString(s.out, "1")
		}

		return
	}

	id := r.uint32()

	if err := s.process(packet[0], id, r); err != nil {
		s.status(id, err)
	}
}

func (s *server) begin(packetType byte, id uint32) {
	s.out = append(s.out[:0], packetType)
	s.out = binary.BigEndian.AppendUint32(s.out, id)
}

// errNone is the status of a request that only needs to be confirmed.
var errNone = errors.New("success")

func (s *server) status(id uint32, err error) {
	code := uint32(statusFailure)

	switch {
	case err == errNone:
		code = statusOK
	case errors.Is(err, io.EOF):
		code = statusEOF
	case errors.Is(err, fs.ErrNotExist):
		code = statusNoSuchFile
	case errors.Is(err, fs.ErrPermission):
		code = statusPermissionDenied
	case errors.Is(err, errors.ErrUnsupported):
		code = statusUnsupported
	}

	s.begin(typeStatus, id)
	s.out = binary.BigEndian.AppendUint32(s.out, code)
	s.out = appendString(s.out, err.Error())
	s.out = appendString(s.out, "")
}

// process handles a request. It either prepares a response and returns nil, or
// returns the status to respond with.
func (s *server) process(packetType byte, id uint32, r *reader) error {
	switch packetType {
	case typeOpen:
		name, flags, attrs := clean(r.string()), r.uint32(), r.attributes()

		if r.err != nil {
			return r.err
		}

		return s.open(id, name, flags, attrs)

	case typeOpendir:
		name := clean(r.string())

		if r.err != nil {
			return r.err
		}

		dir, err := s.root.Open(name)

		if err != nil {
			return err
		}

		s.addHandle(id, &handle{File: dir, name: name})

		return nil

	case typeClose:
		key := r.string()
		h, err := s.handle(r, key)

		if err != nil {
			return err
		}

		delete(s.handles, key)

		return status(h.Close())

	case typeRead:
		h, err := s.handle(r, r.string())
		offset, length := r.uint64(), r.uint32()

		if err := errors.Join(err, r.err); err != nil {
			return err
		}

		return s.readFile(id, h, int64(offset), int(min(length, maxRead)))

	case typeWrite:
		h, err := s.handle(r, r.string())
		offset, data := r.uint64(), r.bytes()

		if err := errors.Join(err, r.err); err != nil {
			return err
		}

		_, err = h.WriteAt(data, int64(offset))

		return status(err)

	case typeReaddir:
		h, err := s.handle(r, r.string())

		if err != nil {
			return err
		}

		return s.readDir(id, h)

	case typeStat, typeLstat:
		name := clean(r.string())

		if r.err != nil {
			return r.err
		}

		stat := s.root.Stat

		if packetType == typeLstat {
			stat = s.root.Lstat
		}

		info, err := stat(name)

		return s.attributes(id, info, err)

	case typeFstat:
		h, err := s.handle(r, r.string())

		if err != nil {
			return err
		}

		info, err := h.Stat()

		return s.attributes(id, info, err)

	case typeSetstat:
		name, attrs := clean(r.string()), r.attributes()

		if r.err != nil {
			return r.err
		}

		return status(s.setAttributes(name, attrs))

	case typeFsetstat:
		h, err := s.handle(r, r.string())
		attrs := r.attributes()

		if err := errors.Join(err, r.err); err != nil {
			return err
		}

		return status(s.setHandleAttributes(h, attrs))

	case typeMkdir:
		name, attrs := clean(r.string()), r.attributes()

		if r.err != nil {
			return r.err
		}

		return status(s.root.Mkdir(name, attrs.permissions(0o755)))

	case typeRemove, typeRmdir:
		name := clean(r.string())

		if r.err != nil {
			return r.err
		}

		info, err := s.root.Lstat(name)

		if err != nil {
			return err
		}

		if info.IsDir() != (packetType == typeRmdir) {
			if info.IsDir() {
				return errors.New("is a directory")
			}

			return errors.New("not a directory")
		}

		// Never recursive: a directory has to be empty.
		return status(s.root.Remove(name))

	case typeRename:
		from, to := clean(r.string()), clean(r.string())

		if r.err != nil {
			return r.err
		}

		// Unlike the extension, this must not replace anything.
		if _, err := s.root.Lstat(to); err == nil {
			return fs.ErrExist
		}

		return status(s.root.Rename(from, to))

	case typeReadlink:
		name := clean(r.string())

		if r.err != nil {
			return r.err
		}

		target, err := s.root.Readlink(name)

		if err != nil {
			return err
		}

		s.name(id, filepath.ToSlash(target))

		return nil

	case typeSymlink:
		// The specification has these the other way round, but everyone follows
		// OpenSSH. The target is not ours to interpret: it is up to the client,
		// and root does not follow it out of the directory.
		target, name := r.string(), clean(r.string())

		if r.err != nil {
			return r.err
		}

		return status(s.root.Symlink(filepath.FromSlash(target), name))

	case typeRealpath:
		name := r.string()

		if r.err != nil {
			return r.err
		}

		s.name(id, path.Clean("/"+name))

		return nil

	case typeExtended:
		return s.extended(r)
	}

	return errors.ErrUnsupported
}

func (s *server) extended(r *reader) error {
	switch r.string() {
	case extPosixRename:
		from, to := clean(r.string()), clean(r.string())

		if r.err != nil {
			return r.err
		}

		return status(s.root.Rename(from, to))

	case extHardlink:
		from, to := clean(r.string()), clean(r.string())

		if r.err != nil {
			return r.err
		}

		return status(s.root.Link(from, to))

	case extFsync:
		h, err := s.handle(r, r.string())

		if err != nil {
			return err
		}

		return status(h.Sync())
	}

	return errors.ErrUnsupported
}

// status turns the result of an operation into that of a request.
func status(err error) error {
	if err == nil {
		return errNone
	}

	return err
}

// clean makes a path relative to the root.
func clean(name string) string {
	name = path.Clean("/" + name)[1:]

	if name == "" {
		return "."
	}

	return name
}

func (s *server) addHandle(id uint32, h *handle) {
	s.lastHandle++

	key := strconv.FormatUint(s.lastHandle, 10)
	s.handles[key] = h

	s.begin(typeHandle, id)
	s.out = appendString(s.out, key)
}

func (s *server) handle(r *reader, key string) (*handle, error) {
	if r.err != nil {
		return nil, r.err
	}

	h, ok := s.handles[key]

	if !ok {
		return nil, fs.ErrInvalid
	}

	return h, nil
}

func (s *server) open(id uint32, name string, flags uint32, attrs attributes) error {
	var mode int

	switch flags & (openRead | openWrite) {
	case openRead | openWrite:
		mode = os.O_RDWR
	case openWrite:
		mode = os.O_WRONLY
	default:
		mode = os.O_RDONLY
	}

	if flags&openCreate != 0 {
		mode |= os.O_CREATE
	}

	if flags&openTrunc != 0 {
		mode |= os.O_TRUNC
	}

	if flags&openExcl != 0 {
		mode |= os.O_EXCL
	}

	// The flag to append is ignored. Every write comes with its offset, which
	// os.File does not allow for files opened with O_APPEND.
	f, err := s.root.OpenFile(name, mode, attrs.permissions(0o644))

	if err != nil {
		return err
	}

	s.addHandle(id, &handle{File: f, name: name})

	return nil
}

func (s *server) readFile(id uint32, h *handle, offset int64, length int) error {
	const header = 1 + 4 + 4

	if cap(s.out) < header+length {
		s.out = make([]byte, 0, header+length)
	}

	n, err := h.ReadAt(s.out[header:header+length], offset)

	// Less than requested is fine, as the client will come back.
	if n == 0 && err != nil {
		return err
	}

	s.begin(typeData, id)
	s.out = binary.BigEndian.AppendUint32(s.out, uint32(n))
	s.out = s.out[:header+n]

	return nil
}

func (s *server) readDir(id uint32, h *handle) error {
	s.begin(typeName, id)
	s.out = binary.BigEndian.AppendUint32(s.out, 0)

	count := 0

	for len(s.out) < maxListing {
		if len(h.entries) == 0 {
			entries, err := h.ReadDir(256)

			if err != nil {
				if count > 0 {
					// Comes up again on the next request.
					break
				}

				return err
			}

			h.entries = entries
		}

		entry := h.entries[0]
		h.entries = h.entries[1:]

		info, err := entry.Info()

		if err != nil {
			// Deleted since the directory was read, as build tools and editors do
			// all the time. The rest is still a valid listing.
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}

			return err
		}

		s.out = appendString(s.out, entry.Name())
		s.out = appendString(s.out, entry.Name())
		s.out = appendAttributes(s.out, info)

		count++
	}

	binary.BigEndian.PutUint32(s.out[5:], uint32(count))

	return nil
}

func (s *server) name(id uint32, name string) {
	s.begin(typeName, id)

	s.out = binary.BigEndian.AppendUint32(s.out, 1)
	s.out = appendString(s.out, name)
	s.out = appendString(s.out, name)
	s.out = binary.BigEndian.AppendUint32(s.out, 0)
}

func (s *server) attributes(id uint32, info fs.FileInfo, err error) error {
	if err != nil {
		return err
	}

	s.begin(typeAttrs, id)
	s.out = appendAttributes(s.out, info)

	return nil
}

func appendAttributes(b []byte, info fs.FileInfo) []byte {
	flags := uint32(attrSize | attrPermissions | attrTimes)
	uid, gid, owned := owner(info)

	if owned {
		flags |= attrOwner
	}

	b = binary.BigEndian.AppendUint32(b, flags)
	b = binary.BigEndian.AppendUint64(b, uint64(info.Size()))

	if owned {
		b = binary.BigEndian.AppendUint32(b, uid)
		b = binary.BigEndian.AppendUint32(b, gid)
	}

	b = binary.BigEndian.AppendUint32(b, fromFileMode(info.Mode()))

	modified := uint32(info.ModTime().Unix())
	b = binary.BigEndian.AppendUint32(b, modified)
	b = binary.BigEndian.AppendUint32(b, modified)

	return b
}

func (s *server) setAttributes(name string, attrs attributes) error {
	// Of a symbolic link, only the owner can be changed here. The rest would
	// apply to whatever it points to, which the client did not ask for.
	if info, err := s.root.Lstat(name); err != nil {
		return err
	} else if info.Mode().Type() == fs.ModeSymlink {
		attrs.flags &= attrOwner
	}

	if attrs.flags&attrSize != 0 {
		f, err := s.root.OpenFile(name, os.O_WRONLY, 0)

		if err != nil {
			return err
		}

		err = f.Truncate(int64(attrs.size))

		if err := errors.Join(err, f.Close()); err != nil {
			return err
		}
	}

	if attrs.flags&attrPermissions != 0 {
		if err := s.root.Chmod(name, toFileMode(attrs.mode)); err != nil {
			return err
		}
	}

	if attrs.flags&attrOwner != 0 {
		if err := s.root.Lchown(name, int(attrs.uid), int(attrs.gid)); err != nil {
			return err
		}
	}

	// Last, since the others change them
	if attrs.flags&attrTimes != 0 {
		return s.root.Chtimes(name, time.Unix(int64(attrs.atime), 0), time.Unix(int64(attrs.mtime), 0))
	}

	return nil
}

// setHandleAttributes works on the open file where possible. It may have been
// renamed or deleted, or its permissions may not allow opening it once more.
func (s *server) setHandleAttributes(h *handle, attrs attributes) error {
	if attrs.flags&attrSize != 0 {
		if err := h.Truncate(int64(attrs.size)); err != nil {
			return err
		}
	}

	if attrs.flags&attrPermissions != 0 {
		if err := h.Chmod(toFileMode(attrs.mode)); err != nil {
			return err
		}
	}

	attrs.flags &^= attrSize | attrPermissions

	if attrs.flags == 0 {
		return nil
	}

	return s.setAttributes(h.name, attrs)
}

// permissions returns those for a new file.
func (a attributes) permissions(fallback fs.FileMode) fs.FileMode {
	if a.flags&attrPermissions == 0 {
		return fallback
	}

	return fs.FileMode(a.mode & modePermission)
}

func toFileMode(mode uint32) fs.FileMode {
	result := fs.FileMode(mode & modePermission)

	if mode&modeSetuid != 0 {
		result |= fs.ModeSetuid
	}

	if mode&modeSetgid != 0 {
		result |= fs.ModeSetgid
	}

	if mode&modeSticky != 0 {
		result |= fs.ModeSticky
	}

	return result
}

func fromFileMode(mode fs.FileMode) uint32 {
	result := uint32(mode.Perm())

	// Windows does not know which files are executable. Without this, no script
	// or program from a Windows machine could be run.
	if runtime.GOOS == "windows" {
		result |= 0o111
	}

	if mode&fs.ModeSetuid != 0 {
		result |= modeSetuid
	}

	if mode&fs.ModeSetgid != 0 {
		result |= modeSetgid
	}

	if mode&fs.ModeSticky != 0 {
		result |= modeSticky
	}

	switch mode.Type() {
	case 0:
		result |= modeRegular
	case fs.ModeDir:
		result |= modeDirectory
	case fs.ModeSymlink:
		result |= modeSymlink
	case fs.ModeNamedPipe:
		result |= modeFIFO
	case fs.ModeSocket:
		result |= modeSocket
	case fs.ModeDevice:
		result |= modeBlock
	case fs.ModeDevice | fs.ModeCharDevice:
		result |= modeCharacter
	}

	return result
}
