package system

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// crlf turns a file as written in these tests into one as found on Windows.
func crlf(s string) string {
	return strings.ReplaceAll(s, "\n", "\r\n")
}

func TestHostsSectionRender(t *testing.T) {
	entries := map[string][]string{
		"127.0.1.2": {"b.test"},
		"127.0.1.1": {"z.test", "a.test"},
	}

	const block = "# Start Section Loop\n127.0.1.1 a.test\n127.0.1.1 z.test\n127.0.1.2 b.test\n# End Section Loop\n"

	tests := []struct {
		name string

		text  string
		hosts map[string][]string

		want string
	}{
		{"append", "127.0.0.1 localhost\n", entries, "127.0.0.1 localhost\n\n" + block},
		{"no newline at the end", "# mine\n127.0.0.1 localhost", entries, "# mine\n127.0.0.1 localhost\n\n" + block},
		{"trailing empty lines stay", "127.0.0.1 localhost\n\n\n", entries, "127.0.0.1 localhost\n\n\n\n" + block},

		{"nothing to add", "127.0.0.1 localhost", nil, "127.0.0.1 localhost"},
		{"nothing to add to odd file", "\n\n  10.0.0.1\tx # y \n\n\n", nil, "\n\n  10.0.0.1\tx # y \n\n\n"},

		{
			"replace in place",
			"127.0.0.1 localhost\n\n# Start Section Loop\n127.0.1.9 old.test\n# End Section Loop\n\n# mine\n10.0.0.1 nas\n", entries,
			"127.0.0.1 localhost\n\n" + block + "\n# mine\n10.0.0.1 nas\n",
		},
		{
			"remove",
			"127.0.0.1 localhost\n\n# Start Section Loop\n127.0.1.9 old.test\n# End Section Loop\n\n# mine\n10.0.0.1 nas\n", nil,
			"127.0.0.1 localhost\n\n# mine\n10.0.0.1 nas\n",
		},
		{
			"entries between duplicate sections stay",
			"# Start Section Loop\n127.0.1.9 old.test\n# End Section Loop\n10.0.0.1 nas\n# Start Section Loop\n127.0.1.8 older.test\n# End Section Loop\n10.0.0.2 printer\n", nil,
			"10.0.0.1 nas\n10.0.0.2 printer\n",
		},
		{
			// Written by a version that was killed or ran out of disk space
			"missing end",
			"127.0.0.1 localhost\n\n# Start Section Loop\n127.0.1.9 old.test\n\n# mine\n10.0.0.1 nas\n", nil,
			"127.0.0.1 localhost\n\n# mine\n10.0.0.1 nas\n",
		},
		{
			"cut off within an entry",
			"127.0.0.1 localhost\n\n# Start Section Loop\n127.0.1.9 old.test\n127.0.1.9 ol", nil,
			"127.0.0.1 localhost\n",
		},
		{
			"missing end followed by a complete section",
			"# Start Section Loop\n127.0.1.9 old.test\n# mine\n10.0.0.1 nas\n# Start Section Loop\n127.0.1.9 old.test\n# End Section Loop\n", entries,
			block + "# mine\n10.0.0.1 nas\n",
		},
		{"missing start", "127.0.0.1 localhost\n# End Section Loop\n10.0.0.1 nas\n", nil, "127.0.0.1 localhost\n10.0.0.1 nas\n"},

		{
			"other sections and similar names",
			"# Start Section Loop Gateway\n127.0.3.1 g.test\n# End Section Loop Gateway\n", entries,
			"# Start Section Loop Gateway\n127.0.3.1 g.test\n# End Section Loop Gateway\n\n" + block,
		},
		{
			"added by Docker Desktop",
			"# Added by Docker Desktop\n192.168.1.5 host.docker.internal\n127.0.0.1 kubernetes.docker.internal\n# End of section\n", entries,
			"# Added by Docker Desktop\n192.168.1.5 host.docker.internal\n127.0.0.1 kubernetes.docker.internal\n# End of section\n\n" + block,
		},
		{"byte order mark stays", "\ufeff127.0.0.1 localhost\n", entries, "\ufeff127.0.0.1 localhost\n\n" + block},
		{"umlauts in an old encoding stay", "# f\xfcr mich\n127.0.0.1 localhost\n", entries, "# f\xfcr mich\n127.0.0.1 localhost\n\n" + block},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &HostsSection{name: "Loop", hosts: tt.hosts}

			check := func(text, want string) {
				t.Helper()

				got, err := s.render(text)

				if err != nil {
					t.Fatal(err)
				}

				if got != want {
					t.Errorf("render(%q)\n got %q\nwant %q", text, got, want)
				}

				if again, _ := s.render(got); again != got {
					t.Errorf("rendering again changed the file\n got %q\nwant %q", again, got)
				}
			}

			check(tt.text, tt.want)

			if strings.Contains(tt.text, "\n") {
				check(crlf(tt.text), crlf(tt.want))
			}
		})
	}
}

func TestHostsSectionRenderEmptyFile(t *testing.T) {
	s := &HostsSection{name: "Loop", hosts: map[string][]string{"127.0.1.1": {"a.test"}}}

	want := "# Start Section Loop\n127.0.1.1 a.test\n# End Section Loop\n"

	if runtime.GOOS == "windows" {
		want = crlf(want)
	}

	if got, err := s.render(""); err != nil || got != want {
		t.Errorf("got %q, %v; want %q", got, err, want)
	}
}

// An editor or a sync tool may convert the line endings of parts of the file.
func TestHostsSectionRenderMixedLineEndings(t *testing.T) {
	s := &HostsSection{name: "Loop"}

	got, err := s.render("127.0.0.1 localhost\r\n\n# Start Section Loop\n127.0.1.9 old.test\r\n# End Section Loop\r\n10.0.0.1 nas\n")

	if want := "127.0.0.1 localhost\r\n10.0.0.1 nas\n"; err != nil || got != want {
		t.Errorf("got %q, %v; want %q", got, err, want)
	}
}

func TestHostsSectionRejectsUTF16(t *testing.T) {
	for name, text := range map[string]string{
		"little endian": "\xff\xfe1\x002\x007\x00",
		"big endian":    "\xfe\xff\x001\x002\x007",
		"no mark":       "1\x002\x007\x00",
	} {
		t.Run(name, func(t *testing.T) {
			path := hostsFile(t, text)

			s := section(t, "Loop")
			s.Add("127.0.1.1", "a.test")

			if err := s.Flush(); err == nil || !strings.Contains(err.Error(), "UTF-8") {
				t.Errorf("got error %v, want one that tells what to do", err)
			}

			if got := readFile(t, path); got != text {
				t.Errorf("file was changed to %q", got)
			}
		})
	}
}

// What a session adds has to be gone afterwards, to the byte.
func TestHostsSectionRestoresFile(t *testing.T) {
	for name, text := range map[string]string{
		"unix":    "127.0.0.1 localhost\n\n# mine\n10.0.0.1 nas\n\n",
		"windows": crlf("# Copyright (c) 1993-2009 Microsoft Corp.\n#\n#\t127.0.0.1       localhost\n\n"),
		"empty":   "",
	} {
		t.Run(name, func(t *testing.T) {
			path := hostsFile(t, text)

			a, b := section(t, "Loop Catapult"), section(t, "Loop Gateway")

			for i := range 3 {
				a.Add("127.0.1.1", strings.Repeat("a", i+1)+".test")
				b.Add("127.0.2.1", strings.Repeat("b", i+1)+".test")

				flush(t, a)
				flush(t, b)
			}

			got := readFile(t, path)

			if !strings.Contains(got, "127.0.1.1 aaa.test") || !strings.Contains(got, "127.0.2.1 bbb.test") {
				t.Fatalf("entries are missing:\n%s", got)
			}

			if strings.Contains(text, "\r\n") && strings.Count(got, "\n") != strings.Count(got, "\r\n") {
				t.Errorf("line endings are mixed: %q", got)
			}

			a.Clear()
			b.Clear()

			flush(t, a)
			flush(t, b)

			if got := readFile(t, path); got != text {
				t.Errorf("got %q, want %q", got, text)
			}
		})
	}
}

// Each write makes resolvers and virus scanners look at the file again.
func TestHostsSectionDoesNotWriteUnchangedFile(t *testing.T) {
	path := hostsFile(t, "127.0.0.1 localhost\n")

	a, b := section(t, "A"), section(t, "B")

	a.Add("127.0.1.1", "a.test")
	b.Add("127.0.2.1", "b.test")

	flush(t, a)
	flush(t, b)

	// Root may write regardless, but a changed time gives it away.
	before, err := os.Stat(path)

	if err != nil {
		t.Fatal(err)
	}

	old := before.ModTime().Add(-3600e9)

	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}

	before, _ = os.Stat(path)

	flush(t, a)
	flush(t, b)

	if after, _ := os.Stat(path); !after.ModTime().Equal(before.ModTime()) {
		t.Error("the file was written although nothing has changed")
	}
}

func TestHostsSectionKeepsFile(t *testing.T) {
	path := hostsFile(t, "127.0.0.1 localhost\n")

	before, err := os.Stat(path)

	if err != nil {
		t.Fatal(err)
	}

	s := section(t, "Loop")
	s.Add("127.0.1.1", "a.test")
	flush(t, s)

	// /etc/hosts of a container is a mount, which cannot be replaced.
	if after, _ := os.Stat(path); !os.SameFile(before, after) {
		t.Error("the file was replaced by another one")
	} else if after.Mode() != before.Mode() {
		t.Errorf("mode changed from %v to %v", before.Mode(), after.Mode())
	}

	if files, _ := os.ReadDir(filepath.Dir(path)); len(files) != 1 {
		t.Errorf("files were left behind: %v", files)
	}
}

func TestHostsSectionCreatesMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hosts")
	t.Setenv("HOSTS_PATH", path)

	s := section(t, "Loop")
	s.Add("127.0.1.1", "a.test")
	flush(t, s)

	if got := readFile(t, path); !strings.Contains(got, "127.0.1.1 a.test") {
		t.Errorf("got %q", got)
	}
}

func TestHostsSectionReportsErrors(t *testing.T) {
	t.Setenv("HOSTS_PATH", filepath.Join(t.TempDir(), "missing", "hosts"))

	s := section(t, "Loop")
	s.Add("127.0.1.1", "a.test")

	if err := s.Flush(); err == nil {
		t.Error("no error for a file that cannot be created")
	}
}

func TestHostsPath(t *testing.T) {
	path, err := hostsPath()

	if err != nil {
		t.Fatal(err)
	}

	if !filepath.IsAbs(path) || filepath.Base(path) != "hosts" {
		t.Errorf("got %q", path)
	}

	if _, err := os.Stat(filepath.Dir(path)); err != nil {
		t.Error(err)
	}
}

func flush(t *testing.T, s *HostsSection) {
	t.Helper()

	if err := s.Flush(); err != nil {
		t.Fatalf("flush %s: %v", s.name, err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()

	data, err := os.ReadFile(path)

	if err != nil {
		t.Fatal(err)
	}

	return string(data)
}
