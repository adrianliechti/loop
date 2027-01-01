package sftp

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestInit(t *testing.T) {
	c := serve(t, t.TempDir())

	go c.conn.Write([]byte{0, 0, 0, 5, typeInit, 0, 0, 0, 3})

	response := c.receive()
	r := &reader{data: response[1:]}

	if response[0] != typeVersion || r.uint32() != 3 {
		t.Fatalf("got %q, want version 3", response)
	}

	extensions := make(map[string]string)

	for len(r.data) > 0 && r.err == nil {
		name := r.string()
		extensions[name] = r.string()
	}

	// Without the first, sshfs deletes the target before renaming a file.
	for _, name := range []string{extPosixRename, extHardlink, extFsync} {
		if extensions[name] != "1" {
			t.Errorf("%s is not announced", name)
		}
	}
}

func TestReadWrite(t *testing.T) {
	dir := t.TempDir()
	c := serve(t, dir)

	h := c.mustOpen("/a.txt", openRead|openWrite|openCreate)

	c.check(c.do(typeWrite, h, uint64(0), "hello"))
	c.check(c.do(typeWrite, h, uint64(5), " world"))

	if got := readFile(t, filepath.Join(dir, "a.txt")); got != "hello world" {
		t.Errorf("file contains %q", got)
	}

	if got, err := c.read(h, 6, 100); err != nil || got != "world" {
		t.Errorf("read %q, %v", got, err)
	}

	if _, err := c.read(h, 11, 100); !errors.Is(err, statusError(statusEOF)) {
		t.Errorf("got %v at the end of the file", err)
	}

	c.check(c.do(typeClose, h))

	if _, err := c.read(h, 0, 1); !errors.Is(err, statusError(statusFailure)) {
		t.Errorf("got %v for a closed file", err)
	}
}

// A handle opened by ">>" gets its writes with offsets, and not just at the end
// of the file.
func TestAppend(t *testing.T) {
	const openAppend = 0x04

	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "log"), "one\n", 0o644)

	c := serve(t, dir)
	h := c.mustOpen("/log", openWrite|openAppend)

	c.check(c.do(typeWrite, h, uint64(4), "two\n"))
	c.check(c.do(typeClose, h))

	if got := readFile(t, filepath.Join(dir, "log")); got != "one\ntwo\n" {
		t.Errorf("file contains %q", got)
	}
}

func TestOpenFlags(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "a"), "content", 0o644)

	c := serve(t, dir)

	if _, err := c.open("/missing", openRead); !errors.Is(err, statusError(statusNoSuchFile)) {
		t.Errorf("got %v for a missing file", err)
	}

	if _, err := c.open("/a", openWrite|openCreate|openExcl); !errors.Is(err, statusError(statusFailure)) {
		t.Errorf("got %v for an exclusive file that exists", err)
	}

	c.check(c.do(typeClose, c.mustOpen("/a", openWrite|openCreate)))

	if got := readFile(t, filepath.Join(dir, "a")); got != "content" {
		t.Errorf("file contains %q after opening it", got)
	}

	c.check(c.do(typeClose, c.mustOpen("/a", openWrite|openCreate|openTrunc)))

	if got := readFile(t, filepath.Join(dir, "a")); got != "" {
		t.Errorf("file contains %q after truncating it", got)
	}
}

// Clients send the next requests without waiting for a response. They have to
// take effect in this order, or overlapping writes corrupt the file.
func TestRequestsInOrder(t *testing.T) {
	dir := t.TempDir()
	c := serve(t, dir)

	h := c.mustOpen("/a", openRead|openWrite|openCreate)

	var packets []packet

	for i := range 200 {
		packets = append(packets, c.packet(typeWrite, h, uint64(0), strings.Repeat(string(rune('a'+i%26)), 4096)))
	}

	packets = append(packets,
		c.packet(typeRead, h, uint64(0), 4096),
		c.packet(typeClose, h),
		c.packet(typeExtended, extPosixRename, "/a", "/b"),
		c.packet(typeLstat, "/b"),
	)

	responses := c.send(packets...)

	r, err := c.parse(typeData, responses[200])
	c.check(err)

	want := strings.Repeat(string(rune('a'+199%26)), 4096)

	if r.string() != want || readFile(t, filepath.Join(dir, "b")) != want {
		t.Error("the last write did not win")
	}

	if _, err := c.parse(typeAttrs, responses[203]); err != nil {
		t.Error(err)
	}
}

func TestLargeFile(t *testing.T) {
	dir := t.TempDir()
	content := strings.Repeat("0123456789abcdef", 64<<10)
	writeFile(t, filepath.Join(dir, "big"), content, 0o644)

	c := serve(t, dir)
	h := c.mustOpen("/big", openRead)

	// Read ahead like the kernel does.
	var packets []packet

	for offset := 0; offset < len(content); offset += 64 << 10 {
		packets = append(packets, c.packet(typeRead, h, uint64(offset), 64<<10))
	}

	var got strings.Builder

	for _, response := range c.send(packets...) {
		r, err := c.parse(typeData, response)
		c.check(err)

		got.Write(r.bytes())
	}

	if got.String() != content {
		t.Error("content differs")
	}

	// Whatever somebody asks for, this must not allocate as much.
	if data, err := c.read(h, 0, 1<<31-1); err != nil || len(data) != maxRead {
		t.Errorf("got %d bytes, %v", len(data), err)
	}
}

func TestStat(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "a"), "12345", 0o640)

	modified := time.Unix(1_700_000_000, 0)

	if err := os.Chtimes(filepath.Join(dir, "a"), modified, modified); err != nil {
		t.Fatal(err)
	}

	c := serve(t, dir)

	a, err := c.stat(typeStat, "/a")
	c.check(err)

	if a.size != 5 || a.mtime != uint32(modified.Unix()) || a.mode&^modePermission != modeRegular {
		t.Errorf("got %+v", a)
	}

	if runtime.GOOS == "windows" {
		// It does not know, so that everything has to be executable.
		if a.mode&0o111 != 0o111 {
			t.Errorf("mode is %o", a.mode)
		}
	} else if a.mode != modeRegular|0o640 || int(a.uid) != os.Getuid() {
		t.Errorf("got %+v", a)
	}

	if a, err := c.stat(typeStat, "/"); err != nil || a.mode&^modePermission != modeDirectory {
		t.Errorf("got %+v, %v for the root", a, err)
	}

	if _, err := c.stat(typeStat, "/a/b"); err == nil {
		t.Error("no error for a file below a file")
	}
}

// Programs create a temporary file, delete it, and continue to use it.
func TestDeletedFile(t *testing.T) {
	dir := t.TempDir()
	c := serve(t, dir)

	h := c.mustOpen("/tmp", openRead|openWrite|openCreate)

	c.check(c.do(typeWrite, h, uint64(0), "hello"))

	if err := c.do(typeRemove, "/tmp"); err != nil {
		if runtime.GOOS == "windows" {
			t.Skip("open files cannot be deleted:", err)
		}

		t.Fatal(err)
	}

	r, err := c.call(typeAttrs, typeFstat, h)
	c.check(err)

	if a := r.attributes(); a.size != 5 {
		t.Errorf("got size %d, want 5", a.size)
	}

	c.check(c.do(typeFsetstat, h, attrSize, uint64(2)))

	if got, err := c.read(h, 0, 10); err != nil || got != "he" {
		t.Errorf("read %q, %v", got, err)
	}
}

func TestPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("not supported by Windows")
	}

	dir := t.TempDir()
	c := serve(t, dir)

	mode := func(name string) os.FileMode {
		t.Helper()

		info, err := os.Stat(filepath.Join(dir, name))

		if err != nil {
			t.Fatal(err)
		}

		return info.Mode()
	}

	// Private keys must not be readable by others, not even for a moment.
	c.mustOpen("/key", openWrite|openCreate, attrPermissions, 0o100600)

	if got := mode("key"); got != 0o600 {
		t.Errorf("file was created with %v", got)
	}

	c.check(c.do(typeMkdir, "/private", attrPermissions, 0o700))

	if got := mode("private").Perm(); got != 0o700 {
		t.Errorf("directory was created with %v", got)
	}

	c.check(c.do(typeSetstat, "/key", attrPermissions, 0o104755))

	if got := mode("key"); got != 0o755|os.ModeSetuid {
		t.Errorf("got %v after chmod", got)
	}

	if a, err := c.stat(typeStat, "/key"); err != nil || a.mode != 0o104755 {
		t.Errorf("got %o, %v", a.mode, err)
	}

	// git creates its objects read-only and writes to them afterwards.
	h := c.mustOpen("/object", openWrite|openCreate, attrPermissions, 0o100444)

	c.check(c.do(typeWrite, h, uint64(0), "x"))
	c.check(c.do(typeFsetstat, h, attrSize, uint64(0)))
	c.check(c.do(typeFsetstat, h, attrPermissions, 0o100400))

	if got := mode("object"); got != 0o400 {
		t.Errorf("got %v after fchmod", got)
	}
}

func TestSetattr(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "a"), "12345", 0o644)

	c := serve(t, dir)

	// "cp -p" and "tar" do all of it at once.
	c.check(c.do(typeSetstat, "/a", attrSize|attrPermissions|attrTimes, uint64(3), 0o644, 1_600_000_000, 1_600_000_001))

	info, err := os.Stat(filepath.Join(dir, "a"))

	if err != nil {
		t.Fatal(err)
	}

	if info.Size() != 3 || info.ModTime().Unix() != 1_600_000_001 {
		t.Errorf("got %d bytes from %v", info.Size(), info.ModTime())
	}

	if err := c.do(typeSetstat, "/missing", attrPermissions, 0o644); !errors.Is(err, statusError(statusNoSuchFile)) {
		t.Errorf("got %v for a missing file", err)
	}

	// An extension nobody uses, which is still to be skipped correctly.
	c.check(c.do(typeSetstat, "/a", uint32(attrExtended), 2, "a", "b", "c", "d"))
}

func TestListing(t *testing.T) {
	dir := t.TempDir()
	want := 1500

	for i := range want {
		writeFile(t, filepath.Join(dir, fmt.Sprintf("%04d-%s", i, strings.Repeat("x", 40))), "", 0o644)
	}

	c := serve(t, dir)

	entries, packets, err := c.list("/")
	c.check(err)

	if len(entries) != want || packets < 2 {
		t.Errorf("got %d entries in %d packets, want %d in several", len(entries), packets, want)
	}

	c.check(c.do(typeMkdir, "/empty", 0))

	if entries, _, err := c.list("/empty"); err != nil || len(entries) != 0 {
		t.Errorf("got %v, %v for an empty directory", entries, err)
	}

	if _, _, err := c.list("/missing"); !errors.Is(err, statusError(statusNoSuchFile)) {
		t.Errorf("got %v for a missing directory", err)
	}
}

// The listing says what an entry is, so that "ls -l" needs no more requests.
func TestListingAttributes(t *testing.T) {
	dir := t.TempDir()

	writeFile(t, filepath.Join(dir, "file"), "123", 0o644)

	if err := os.Mkdir(filepath.Join(dir, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Broken, which must not break the listing
	symlink(t, "missing", filepath.Join(dir, "link"))

	entries, _, err := serve(t, dir).list("/")

	if err != nil {
		t.Fatal(err)
	}

	for name, want := range map[string]uint32{"file": modeRegular, "dir": modeDirectory, "link": modeSymlink} {
		if got := entries[name].mode &^ modePermission; got != want {
			t.Errorf("%s has type %o, want %o", name, got, want)
		}
	}

	if got := entries["file"].size; got != 3 {
		t.Errorf("file has size %d", got)
	}
}

func TestDirectories(t *testing.T) {
	dir := t.TempDir()
	c := serve(t, dir)

	c.check(c.do(typeMkdir, "/a", 0))
	c.check(c.do(typeMkdir, "/a/b", 0))

	if err := c.do(typeMkdir, "/a", 0); !errors.Is(err, statusError(statusFailure)) {
		t.Errorf("got %v for a directory that exists", err)
	}

	writeFile(t, filepath.Join(dir, "a", "f"), "", 0o644)

	for name, request := range map[string]packet{
		"rmdir of a directory with content": c.packet(typeRmdir, "/a"),
		"rmdir of a file":                   c.packet(typeRmdir, "/a/f"),
		"remove of a directory":             c.packet(typeRemove, "/a/b"),
	} {
		if _, err := c.parse(typeStatus, c.send(request)[0]); !errors.Is(err, statusError(statusFailure)) {
			t.Errorf("%s: got %v", name, err)
		}
	}

	c.check(c.do(typeRemove, "/a/f"))
	c.check(c.do(typeRmdir, "/a/b"))
	c.check(c.do(typeRmdir, "/a"))

	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("left with %v", entries)
	}
}

func TestRename(t *testing.T) {
	dir := t.TempDir()

	writeFile(t, filepath.Join(dir, "a"), "a", 0o644)
	writeFile(t, filepath.Join(dir, "b"), "b", 0o644)

	c := serve(t, dir)

	if err := c.do(typeRename, "/a", "/b"); !errors.Is(err, statusError(statusFailure)) {
		t.Errorf("got %v when renaming to a file that exists", err)
	}

	if got := readFile(t, filepath.Join(dir, "b")); got != "b" {
		t.Errorf("the other file contains %q", got)
	}

	// The way editors save a file
	c.check(c.do(typeExtended, extPosixRename, "/a", "/b"))

	if got := readFile(t, filepath.Join(dir, "b")); got != "a" {
		t.Errorf("file contains %q after replacing it", got)
	}

	c.check(c.do(typeRename, "/b", "/c"))

	if _, err := c.stat(typeLstat, "/b"); !errors.Is(err, statusError(statusNoSuchFile)) {
		t.Errorf("got %v for the old name", err)
	}
}

func TestHardlink(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "a"), "a", 0o644)

	c := serve(t, dir)
	c.check(c.do(typeExtended, extHardlink, "/a", "/b"))

	a, _ := os.Stat(filepath.Join(dir, "a"))
	b, _ := os.Stat(filepath.Join(dir, "b"))

	if !os.SameFile(a, b) {
		t.Error("files are not the same")
	}
}

func TestFsync(t *testing.T) {
	c := serve(t, t.TempDir())
	h := c.mustOpen("/a", openWrite|openCreate)

	c.check(c.do(typeExtended, extFsync, h))
}

func TestSymlinks(t *testing.T) {
	dir := t.TempDir()

	// Probes for the privilege
	symlink(t, "x", filepath.Join(dir, "probe"))

	writeFile(t, filepath.Join(dir, "a"), "a", 0o644)
	before, _ := os.Stat(filepath.Join(dir, "a"))

	c := serve(t, dir)

	// The container may use any target, which only means something to it.
	for name, target := range map[string]string{"/rel": "a", "/up": "../pkg/cli.js", "/abs": "/etc/hostname"} {
		c.check(c.do(typeSymlink, target, name))

		r, err := c.call(typeName, typeReadlink, name)
		c.check(err)

		if n, got := r.uint32(), r.string(); n != 1 || got != target {
			t.Errorf("%s leads to %q, want %q", name, got, target)
		}

		if a, err := c.stat(typeLstat, name); err != nil || a.mode&^modePermission != modeSymlink {
			t.Errorf("%s: got %+v, %v", name, a, err)
		}
	}

	if a, err := c.stat(typeStat, "/rel"); err != nil || a.size != 1 {
		t.Errorf("got %+v, %v when following a link", a, err)
	}

	// "cp -a" and "tar" set the attributes of links as well. What they lead to
	// must not change.
	c.check(c.do(typeSetstat, "/rel", attrSize|attrPermissions|attrTimes, uint64(0), 0o777, 1, 1))

	if after, _ := os.Stat(filepath.Join(dir, "a")); after.Size() != 1 || after.Mode() != before.Mode() || !after.ModTime().Equal(before.ModTime()) {
		t.Errorf("attributes of the target have changed: %v", after)
	}

	c.check(c.do(typeRemove, "/rel"))

	if _, err := os.Stat(filepath.Join(dir, "a")); err != nil {
		t.Error("removing a link removed the target")
	}
}

// Nothing outside of the directory can be reached, whatever the container does.
func TestConfined(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "shared")

	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	secret := filepath.Join(parent, "secret")
	writeFile(t, secret, "secret", 0o600)

	c := serve(t, dir)

	for _, name := range []string{"../secret", "/../secret", "/x/../../secret", "/../../../../" + filepath.ToSlash(secret)} {
		if _, err := c.open(name, openRead); err == nil {
			t.Errorf("%s could be opened", name)
		}
	}

	symlink(t, "../secret", filepath.Join(dir, "rel"))
	symlink(t, secret, filepath.Join(dir, "abs"))
	symlink(t, parent, filepath.Join(dir, "up"))

	for name, request := range map[string]packet{
		"read relative":     c.packet(typeOpen, "/rel", openRead, 0),
		"read absolute":     c.packet(typeOpen, "/abs", openRead, 0),
		"read by directory": c.packet(typeOpen, "/up/secret", openRead, 0),
		"write":             c.packet(typeOpen, "/rel", openWrite|openTrunc, 0),
		"create":            c.packet(typeOpen, "/up/new", openWrite|openCreate, 0),
		"list":              c.packet(typeOpendir, "/up"),
		"stat":              c.packet(typeStat, "/rel"),
		"mkdir":             c.packet(typeMkdir, "/up/new", 0),
		"remove":            c.packet(typeRemove, "/up/secret"),
		"rename from":       c.packet(typeExtended, extPosixRename, "/up/secret", "/stolen"),
		"rename to":         c.packet(typeExtended, extPosixRename, "/rel", "/up/new"),
		"hardlink":          c.packet(typeExtended, extHardlink, "/up/secret", "/stolen"),
		"chmod":             c.packet(typeSetstat, "/up/secret", attrPermissions, 0o777),
	} {
		if response := c.send(request)[0]; response[0] != typeStatus || (&reader{data: response[1:]}).uint32() == statusOK {
			t.Errorf("%s leads out of the directory", name)
		}
	}

	if got := readFile(t, secret); got != "secret" {
		t.Errorf("the file outside contains %q", got)
	}

	if entries, _ := os.ReadDir(parent); len(entries) != 2 {
		t.Errorf("the directory outside contains %v", entries)
	}
}

func TestRealpath(t *testing.T) {
	c := serve(t, t.TempDir())

	for name, want := range map[string]string{"": "/", ".": "/", "/a/../b/": "/b", "../..": "/"} {
		r, err := c.call(typeName, typeRealpath, name)
		c.check(err)

		if r.uint32(); r.string() != want {
			t.Errorf("realpath of %q is not %q", name, want)
		}
	}
}

func TestUnsupported(t *testing.T) {
	c := serve(t, t.TempDir())

	for name, request := range map[string]packet{
		"request":   c.packet(42, "x"),
		"extension": c.packet(typeExtended, "statvfs@openssh.com", "/"),
	} {
		if _, err := c.parse(typeStatus, c.send(request)[0]); !errors.Is(err, statusError(statusUnsupported)) {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

// A malformed request gets an error, and the next one works again.
func TestMalformed(t *testing.T) {
	c := serve(t, t.TempDir())

	for packetType := range 256 {
		if packetType == typeInit {
			continue
		}

		// The length of a string exceeds the packet.
		p := c.packet(byte(packetType), 1<<30)

		if response := c.send(p)[0]; response[0] != typeStatus {
			t.Errorf("request %d: got response %d", packetType, response[0])
		}
	}

	if _, err := c.stat(typeStat, "/"); err != nil {
		t.Error(err)
	}
}

func TestDisconnect(t *testing.T) {
	for name, tt := range map[string]struct {
		data string
		want error
	}{
		"between requests": {"", nil},
		"within a header":  {"\x00\x00", io.ErrUnexpectedEOF},
		"within a request": {"\x00\x00\x00\x05\x01", io.ErrUnexpectedEOF},
		"empty request":    {"\x00\x00\x00\x00", errAny},
		"huge request":     {"\xff\xff\xff\xff", errAny},
	} {
		t.Run(name, func(t *testing.T) {
			c := serve(t, t.TempDir())

			c.conn.Write([]byte(tt.data))

			if !errors.Is(tt.want, errAny) {
				c.conn.Close()
			}

			select {
			case err := <-c.result:
				if !errors.Is(err, tt.want) && (tt.want != errAny || err == nil) {
					t.Errorf("got %v, want %v", err, tt.want)
				}
			case <-time.After(5 * time.Second):
				t.Error("still serving")
			}
		})
	}
}

var errAny = errors.New("any error")

// Whatever is sent, the server neither crashes nor leaves the directory.
func FuzzRespond(f *testing.F) {
	c := &client{}

	for _, p := range []packet{
		c.packet(typeInit),
		c.packet(typeOpen, "/a", openRead|openWrite|openCreate, 0),
		c.packet(typeRead, "1", uint64(0), 10),
		c.packet(typeSetstat, "/a", attrSize|attrPermissions|attrTimes, uint64(3), 0o644, 1, 1),
		c.packet(typeExtended, extPosixRename, "/a", "/b"),
	} {
		f.Add(p.data[4:])
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) == 0 {
			return
		}

		root, err := os.OpenRoot(t.TempDir())

		if err != nil {
			t.Fatal(err)
		}

		defer root.Close()

		s := &server{root: root, handles: make(map[string]*handle)}
		defer s.closeHandles()

		s.respond(c.packet(typeOpen, "/a", openRead|openWrite|openCreate, 0).data[4:])
		s.respond(data)

		if len(s.out) < 5 {
			t.Errorf("response %q is too short", s.out)
		}
	})
}
