package system

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Two instances of loop may run at the same time, such as "connect" for two
// namespaces. TestMain turns the test binary into the other one.
func TestMain(m *testing.M) {
	if name := os.Getenv("TEST_HOSTS_SECTION"); name != "" {
		if err := flushRepeatedly(name); err != nil {
			os.Stderr.WriteString(err.Error())
			os.Exit(1)
		}

		os.Exit(0)
	}

	os.Exit(m.Run())
}

const flushRounds = 50

func flushRepeatedly(name string) error {
	s, err := NewHostsSection(name)

	if err != nil {
		return err
	}

	for i := range flushRounds {
		s.Add("127.0.1.1", name+strconv.Itoa(i)+".test")

		if err := s.Flush(); err != nil {
			return err
		}
	}

	return nil
}

func TestHostsSectionConcurrentProcesses(t *testing.T) {
	path := hostsFile(t, "127.0.0.1 localhost\n")

	names := []string{"a", "b", "c"}

	var cmds []*exec.Cmd
	var outputs []*strings.Builder

	for _, name := range names {
		output := new(strings.Builder)

		cmd := exec.Command(os.Args[0])
		cmd.Env = append(os.Environ(), "HOSTS_PATH="+path, "TEST_HOSTS_SECTION="+name)
		cmd.Stderr = output

		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}

		cmds = append(cmds, cmd)
		outputs = append(outputs, output)
	}

	for i, cmd := range cmds {
		if err := cmd.Wait(); err != nil {
			t.Fatalf("%v: %s", err, outputs[i])
		}
	}

	got := readFile(t, path)

	for _, name := range names {
		if want := "127.0.1.1 " + name + strconv.Itoa(flushRounds-1) + ".test\n"; !strings.Contains(got, want) {
			t.Errorf("%q is missing", want)
		}
	}

	if n := strings.Count(got, "\n"); n != 1+4*len(names) {
		t.Errorf("got %d lines, want %d:\n%s", n, 1+4*len(names), got)
	}
}

func TestLockFile(t *testing.T) {
	path := hostsFile(t, "")

	open := func() *os.File {
		f, err := os.OpenFile(path, os.O_RDWR, 0)

		if err != nil {
			t.Fatal(err)
		}

		return f
	}

	a, b := open(), open()
	defer b.Close()

	if err := lockFile(a); err != nil {
		t.Fatal(err)
	}

	locked := make(chan error, 1)

	go func() {
		locked <- lockFile(b)
	}()

	select {
	case <-locked:
		t.Fatal("the file could be locked twice")
	case <-time.After(100 * time.Millisecond):
	}

	a.Close()

	select {
	case err := <-locked:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the lock was not released")
	}
}
