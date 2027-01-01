package system

import (
	"net"
	"strconv"
	"time"
)

// Listen listens on the preferred port of 127.0.0.1, or on any free one if that
// is in use or 0.
//
// It is the better choice over FreePort wherever the server takes a listener,
// since nobody else can get hold of the port in between.
func Listen(preference int) (net.Listener, error) {
	if preference > 0 && PortFree(preference) {
		if l, err := net.Listen("tcp", localAddr("127.0.0.1", preference)); err == nil {
			return l, nil
		}
	}

	return net.Listen("tcp", "127.0.0.1:0")
}

// FreePort returns the preferred port if nobody uses it on this machine, or any
// free one if that is in use or 0.
func FreePort(preference int) (int, error) {
	if preference > 0 && PortFree(preference) {
		return preference, nil
	}

	var result error

	// A random port that is free for IPv4 may still be taken for IPv6, in which
	// case "localhost" would lead to somebody else.
	for range 10 {
		l, err := net.Listen("tcp", "127.0.0.1:0")

		if err != nil {
			return 0, err
		}

		port := l.Addr().(*net.TCPAddr).Port
		result = listenable("::1", port)

		l.Close()

		if result == nil {
			return port, nil
		}
	}

	return 0, result
}

// PortFree reports whether a port is available on localhost, which may resolve
// to an IPv4 or IPv6 address.
func PortFree(port int) bool {
	for _, host := range []string{"127.0.0.1", "::1"} {
		if listenable(host, port) != nil {
			return false
		}
	}

	// On macOS and Windows, it is possible to listen on a specific address next
	// to a server that listens on all of them, and take away its connections.
	for _, host := range []string{"127.0.0.1", "::1"} {
		conn, err := net.DialTimeout("tcp", localAddr(host, port), 100*time.Millisecond)

		if err == nil {
			conn.Close()
			return false
		}
	}

	return true
}

// listenable returns an error if the port is in use. It is not if the machine
// does not have such an address.
func listenable(host string, port int) error {
	l, err := net.Listen("tcp", localAddr(host, port))

	if err != nil {
		if host == "::1" && addressMissing(err) {
			return nil
		}

		return err
	}

	return l.Close()
}

func localAddr(host string, port int) string {
	return net.JoinHostPort(host, strconv.Itoa(port))
}
