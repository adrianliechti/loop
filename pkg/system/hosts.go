package system

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"net/netip"
	"os"
	"runtime"
	"slices"
	"strings"
	"time"
)

// HostsSection is a part of the hosts file, set off by comments. Everything
// else in the file stays as it is.
type HostsSection struct {
	name string
	path string

	hosts map[string][]string
}

func NewHostsSection(name string) (*HostsSection, error) {
	path, ok := os.LookupEnv("HOSTS_PATH")

	if !ok {
		systemPath, err := hostsPath()

		if err != nil {
			return nil, err
		}

		path = systemPath
	}

	return &HostsSection{
		name: name,
		path: path,

		hosts: make(map[string][]string),
	}, nil
}

// Add replaces the entries for address. The hosts are cloned: callers pass a
// slice they keep using (a tunnel's own host list), and Flush must not be able
// to reorder it underneath them.
func (s *HostsSection) Add(address string, hosts ...string) {
	s.hosts[address] = slices.Clone(hosts)
}

func (s *HostsSection) Remove(address string) {
	delete(s.hosts, address)
}

func (s *HostsSection) Clear() {
	clear(s.hosts)
}

// Flush brings this section of the hosts file up to date.
//
// An unchanged file is left untouched: this runs every few seconds, and each
// write makes resolvers and file watchers reload it.
func (s *HostsSection) Flush() error {
	if data, err := os.ReadFile(s.path); err == nil {
		if text, err := s.render(string(data)); err == nil && text == string(data) {
			return nil
		}
	}

	var err error

	// On Windows, virus scanners and others like to look at the file as soon as
	// it changes and keep it locked meanwhile.
	for delay := 25 * time.Millisecond; delay < 2*time.Second; delay *= 2 {
		if err = s.update(); err == nil || !fileInUse(err) {
			return err
		}

		time.Sleep(delay)
	}

	return err
}

// update reads and writes the file under one lock. The catapult and the gateway
// each own a section of the same file and flush concurrently, so without it
// the later writer could bring back what the other one has just removed.
//
// The file is changed in place. Replacing it would lose its permissions, and is
// not possible while another program has it open on Windows or if it is mounted
// into a container.
func (s *HostsSection) update() (err error) {
	f, err := os.OpenFile(s.path, os.O_RDWR|os.O_CREATE, 0o644)

	if err != nil {
		return err
	}

	defer func() {
		err = errors.Join(err, f.Close())
	}()

	// Released on close
	if err := lockFile(f); err != nil {
		return err
	}

	data, err := io.ReadAll(f)

	if err != nil {
		return err
	}

	text, err := s.render(string(data))

	if err != nil || text == string(data) {
		return err
	}

	// What comes before the section, which usually is all that is not ours, is
	// not even written again.
	start := commonPrefix(text, string(data))

	if err := overwrite(f, start, text[start:]); err != nil {
		// Most likely the disk is full. Do not leave half a file behind.
		return errors.Join(err, overwrite(f, start, string(data[start:])))
	}

	return f.Sync()
}

func overwrite(f *os.File, offset int, text string) error {
	if _, err := f.WriteAt([]byte(text), int64(offset)); err != nil {
		return err
	}

	return f.Truncate(int64(offset + len(text)))
}

func commonPrefix(a, b string) int {
	n := min(len(a), len(b))

	for i := range n {
		if a[i] != b[i] {
			return i
		}
	}

	return n
}

// render returns text with this section replaced by the current entries.
func (s *HostsSection) render(text string) (string, error) {
	// PowerShell may turn the file into UTF-16. Windows ignores all of it then,
	// and adding to it would only make things worse.
	if strings.ContainsRune(text, 0) || strings.HasPrefix(text, "\xff\xfe") || strings.HasPrefix(text, "\xfe\xff") {
		return "", fmt.Errorf("%s is not a plain text file: save it with the encoding UTF-8", s.path)
	}

	lines, position := s.cut(strings.SplitAfter(text, "\n"))

	if len(s.hosts) == 0 {
		return strings.Join(lines, ""), nil
	}

	ln := lineEnding(text)
	before := strings.Join(lines[:position], "")
	after := strings.Join(lines[position:], "")

	if before != "" {
		if !strings.HasSuffix(before, "\n") {
			before += ln
		}

		before += ln
	}

	return before + s.section(ln) + after, nil
}

func (s *HostsSection) markers() (start, end string) {
	return "# Start Section " + s.name, "# End Section " + s.name
}

func (s *HostsSection) section(ln string) string {
	start, end := s.markers()

	var b strings.Builder

	b.WriteString(start + ln)

	// Sorted so that an unchanged section renders byte-identical.
	for _, address := range slices.Sorted(maps.Keys(s.hosts)) {
		for _, host := range slices.Sorted(slices.Values(s.hosts[address])) {
			// One per line, as Windows ignores all but the first few.
			b.WriteString(address + " " + host + ln)
		}
	}

	b.WriteString(end + ln)

	return b.String()
}

// cut removes the section, along with the empty line that sets it off from the
// one before. It returns the other lines and where among them the section
// was, or else belongs.
//
// The file may have been edited since, by somebody or something that converts
// line endings. So there may be more than one section, or only parts of it.
func (s *HostsSection) cut(lines []string) ([]string, int) {
	start, end := s.markers()

	var kept []string

	position := -1

	for i := 0; i < len(lines); i++ {
		switch strings.TrimSpace(lines[i]) {
		case start:
			if n := len(kept); n > 0 && strings.TrimSpace(kept[n-1]) == "" {
				kept = kept[:n-1]
			}

			if position < 0 {
				position = len(kept)
			}

			i += sectionLength(lines[i+1:], start, end)

		case end:

		default:
			kept = append(kept, lines[i])
		}
	}

	// Splitting leaves an empty string after the last line.
	if n := len(kept); n > 0 && kept[n-1] == "" {
		kept = kept[:n-1]
	}

	if position < 0 || position > len(kept) {
		position = len(kept)
	}

	return kept, position
}

// sectionLength returns how many of the lines that follow the start of a
// section are part of it.
func sectionLength(lines []string, start, end string) int {
	for i, line := range lines {
		switch strings.TrimSpace(line) {
		case end:
			return i + 1
		case start:
			return entries(lines)
		}
	}

	return entries(lines)
}

// entries returns how many lines in a row map an address. Without an end of the
// section, this is the best guess for what belongs to it.
func entries(lines []string) int {
	for i, line := range lines {
		fields := strings.Fields(line)

		if len(fields) < 2 {
			return i
		}

		if _, err := netip.ParseAddr(fields[0]); err != nil {
			return i
		}
	}

	return len(lines)
}

// lineEnding returns the one that is used in text already.
func lineEnding(text string) string {
	i := strings.Index(text, "\n")

	switch {
	case i > 0 && text[i-1] == '\r':
		return "\r\n"
	case i >= 0:
		return "\n"
	case runtime.GOOS == "windows":
		return "\r\n"
	}

	return "\n"
}
