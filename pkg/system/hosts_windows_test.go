package system

import (
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// openWith opens a file the way another program does that lets others do only
// what is in share.
func openWith(t *testing.T, path string, access, share uint32) windows.Handle {
	t.Helper()

	name, err := windows.UTF16PtrFromString(path)

	if err != nil {
		t.Fatal(err)
	}

	h, err := windows.CreateFile(name, access, share, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)

	if err != nil {
		t.Fatal(err)
	}

	return h
}

// A virus scanner keeps the file to itself for a moment after each change.
func TestHostsSectionWaitsForOtherPrograms(t *testing.T) {
	path := hostsFile(t, "127.0.0.1 localhost\r\n")

	s := section(t, "Loop")
	s.Add("127.0.1.1", "a.test")

	h := openWith(t, path, windows.GENERIC_READ, 0)

	time.AfterFunc(300*time.Millisecond, func() {
		windows.CloseHandle(h)
	})

	flush(t, s)

	if got := readFile(t, path); !strings.Contains(got, "127.0.1.1 a.test\r\n") {
		t.Errorf("got %q", got)
	}
}

func TestHostsSectionGivesUpOnLockedFile(t *testing.T) {
	path := hostsFile(t, "127.0.0.1 localhost\r\n")

	s := section(t, "Loop")
	s.Add("127.0.1.1", "a.test")

	h := openWith(t, path, windows.GENERIC_READ, 0)

	start := time.Now()
	err := s.Flush()

	windows.CloseHandle(h)

	if err == nil {
		t.Error("no error although the file could not be written")
	}

	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("gave up after %v only", d)
	}

	if got := readFile(t, path); got != "127.0.0.1 localhost\r\n" {
		t.Errorf("got %q", got)
	}
}

// The DNS client reads the file the moment it changes, while we still have it
// open. If it cannot, names do not resolve until the next change.
func TestHostsSectionCanBeReadWhileLocked(t *testing.T) {
	path := hostsFile(t, "127.0.0.1 localhost\r\n")

	f, err := os.OpenFile(path, os.O_RDWR, 0)

	if err != nil {
		t.Fatal(err)
	}

	defer f.Close()

	if err := lockFile(f); err != nil {
		t.Fatal(err)
	}

	if got := readFile(t, path); got != "127.0.0.1 localhost\r\n" {
		t.Errorf("got %q", got)
	}

	if _, err := f.WriteAt([]byte("10"), 0); err != nil {
		t.Error(err)
	}
}

// The file can be changed while the DNS client has it open for reading.
func TestHostsSectionWithReader(t *testing.T) {
	path := hostsFile(t, "127.0.0.1 localhost\r\n")

	h := openWith(t, path, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE)
	defer windows.CloseHandle(h)

	s := section(t, "Loop")
	s.Add("127.0.1.1", "a.test")
	flush(t, s)

	s.Clear()
	flush(t, s)

	if got := readFile(t, path); got != "127.0.0.1 localhost\r\n" {
		t.Errorf("got %q", got)
	}
}
