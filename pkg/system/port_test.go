package system

import (
	"net"
	"testing"
)

// occupy listens on a random port of an address and returns it.
func occupy(t *testing.T, address string) int {
	t.Helper()

	l, err := net.Listen("tcp", address)

	if err != nil && addressMissing(err) {
		t.Skip(err)
	}

	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { l.Close() })

	return l.Addr().(*net.TCPAddr).Port
}

// released returns a port that was free a moment ago.
func released(t *testing.T) int {
	t.Helper()

	port, err := FreePort(0)

	if err != nil {
		t.Fatal(err)
	}

	return port
}

func TestPortInUse(t *testing.T) {
	// Each of these gets connections to "localhost", at least sometimes.
	for name, address := range map[string]string{
		"ipv4 loopback": "127.0.0.1:0",
		"ipv6 loopback": "[::1]:0",
		"ipv4 any":      "0.0.0.0:0",
		"any":           ":0",
	} {
		t.Run(name, func(t *testing.T) {
			port := occupy(t, address)

			if PortFree(port) {
				t.Errorf("PortFree(%d) = true", port)
			}

			if got, err := FreePort(port); err != nil || got == port || got == 0 {
				t.Errorf("FreePort(%d) = %d, %v", port, got, err)
			}

			l, err := Listen(port)

			if err != nil {
				t.Fatal(err)
			}

			defer l.Close()

			if got := l.Addr().(*net.TCPAddr).Port; got == port {
				t.Errorf("Listen(%d) took a port that is in use", port)
			}
		})
	}
}

func TestPortPreferred(t *testing.T) {
	port := released(t)

	if !PortFree(port) {
		t.Errorf("PortFree(%d) = false", port)
	}

	if got, err := FreePort(port); err != nil || got != port {
		t.Errorf("FreePort(%d) = %d, %v", port, got, err)
	}

	l, err := Listen(port)

	if err != nil {
		t.Fatal(err)
	}

	defer l.Close()

	if got := l.Addr().(*net.TCPAddr); got.Port != port || !got.IP.IsLoopback() {
		t.Errorf("Listen(%d) listens on %s", port, got)
	}
}

// A connection that has just ended keeps the port busy for a while, which must
// not count as being in use.
func TestPortFreeAfterConnection(t *testing.T) {
	l, err := Listen(0)

	if err != nil {
		t.Fatal(err)
	}

	port := l.Addr().(*net.TCPAddr).Port

	client, err := net.Dial("tcp", l.Addr().String())

	if err != nil {
		t.Fatal(err)
	}

	server, err := l.Accept()

	if err != nil {
		t.Fatal(err)
	}

	server.Close()
	client.Close()
	l.Close()

	if !PortFree(port) {
		t.Error("the port counts as in use")
	}
}

func TestPortRandom(t *testing.T) {
	for _, preference := range []int{0, -1} {
		if got, err := FreePort(preference); err != nil || got < 1024 {
			t.Errorf("FreePort(%d) = %d, %v", preference, got, err)
		}

		l, err := Listen(preference)

		if err != nil {
			t.Fatal(err)
		}

		l.Close()
	}
}

func TestAddressMissing(t *testing.T) {
	// Reserved for documentation, so no machine has it.
	l, err := net.Listen("tcp", "192.0.2.1:0")

	if err == nil {
		l.Close()
		t.Skip("this machine lets programs listen on any address")
	}

	if !addressMissing(err) {
		t.Errorf("not recognized: %v", err)
	}

	l, err = net.Listen("tcp", "127.0.0.1:0")

	if err != nil {
		t.Fatal(err)
	}

	defer l.Close()

	if _, err := net.Listen("tcp", l.Addr().String()); err == nil || addressMissing(err) {
		t.Errorf("a port in use gives %v", err)
	}
}

func TestPortInvalid(t *testing.T) {
	if PortFree(70000) {
		t.Error("PortFree(70000) = true")
	}

	if got, err := FreePort(70000); err != nil || got > 65535 {
		t.Errorf("FreePort(70000) = %d, %v", got, err)
	}
}
