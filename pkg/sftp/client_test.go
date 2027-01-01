package sftp

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"strings"
	"testing"
)

// client sends requests to a server the way sshfs does. It is as simple as
// possible, and made to send what a proper client would not.
type client struct {
	t    *testing.T
	conn net.Conn

	lastID uint32

	// result is what the server has returned.
	result chan error
}

// statusError is a response other than the expected one.
type statusError uint32

func (e statusError) Error() string {
	return fmt.Sprintf("status %d", uint32(e))
}

// serve starts a server for dir.
func serve(t *testing.T, dir string) *client {
	t.Helper()

	root, err := os.OpenRoot(dir)

	if err != nil {
		t.Fatal(err)
	}

	a, b := net.Pipe()
	c := &client{t: t, conn: a, result: make(chan error, 1)}

	go func() {
		c.result <- Serve(b, root)
		b.Close()
	}()

	t.Cleanup(func() {
		a.Close()
		root.Close()
	})

	return c
}

// packet is a request that is not sent yet.
type packet struct {
	id   uint32
	data []byte
}

func (c *client) packet(packetType byte, fields ...any) packet {
	c.lastID++

	b := binary.BigEndian.AppendUint32([]byte{packetType}, c.lastID)

	for _, f := range fields {
		switch f := f.(type) {
		case string:
			b = appendString(b, f)
		case int:
			b = binary.BigEndian.AppendUint32(b, uint32(f))
		case uint32:
			b = binary.BigEndian.AppendUint32(b, f)
		case uint64:
			b = binary.BigEndian.AppendUint64(b, f)
		default:
			c.t.Fatalf("unexpected type %T", f)
		}
	}

	return packet{c.lastID, append(binary.BigEndian.AppendUint32(nil, uint32(len(b))), b...)}
}

// send sends several requests at once. It returns the responses, without the
// ID, which has to match.
func (c *client) send(packets ...packet) [][]byte {
	c.t.Helper()

	var data []byte

	for _, p := range packets {
		data = append(data, p.data...)
	}

	go c.conn.Write(data)

	var result [][]byte

	for _, p := range packets {
		response := c.receive()

		if id := binary.BigEndian.Uint32(response[1:]); id != p.id {
			c.t.Fatalf("got response to %d, want %d", id, p.id)
		}

		result = append(result, append(response[:1:1], response[5:]...))
	}

	return result
}

func (c *client) receive() []byte {
	c.t.Helper()

	var header [4]byte

	if _, err := io.ReadFull(c.conn, header[:]); err != nil {
		c.t.Fatal("no response:", err)
	}

	response := make([]byte, binary.BigEndian.Uint32(header[:]))

	if _, err := io.ReadFull(c.conn, response); err != nil {
		c.t.Fatal("incomplete response:", err)
	}

	return response
}

// call sends a request and checks the type of the response. A status other than
// success is returned as an error.
func (c *client) call(want byte, packetType byte, fields ...any) (*reader, error) {
	c.t.Helper()

	return c.parse(want, c.send(c.packet(packetType, fields...))[0])
}

func (c *client) parse(want byte, response []byte) (*reader, error) {
	c.t.Helper()

	r := &reader{data: response[1:]}

	if response[0] == typeStatus {
		code := r.uint32()

		if code != statusOK {
			return nil, statusError(code)
		}
	}

	if response[0] != want {
		c.t.Fatalf("got response of type %d, want %d", response[0], want)
	}

	return r, nil
}

func (c *client) do(packetType byte, fields ...any) error {
	c.t.Helper()
	_, err := c.call(typeStatus, packetType, fields...)

	return err
}

func (c *client) open(name string, flags int, attrs ...any) (string, error) {
	c.t.Helper()

	if attrs == nil {
		attrs = []any{0}
	}

	r, err := c.call(typeHandle, typeOpen, append([]any{name, flags}, attrs...)...)

	if err != nil {
		return "", err
	}

	return r.string(), r.err
}

func (c *client) mustOpen(name string, flags int, attrs ...any) string {
	c.t.Helper()

	h, err := c.open(name, flags, attrs...)
	c.check(err)

	return h
}

func (c *client) check(err error) {
	c.t.Helper()

	if err != nil {
		c.t.Fatal(err)
	}
}

func (c *client) read(handle string, offset uint64, length int) (string, error) {
	c.t.Helper()

	r, err := c.call(typeData, typeRead, handle, offset, length)

	if err != nil {
		return "", err
	}

	return r.string(), r.err
}

func (c *client) stat(packetType byte, name string) (attributes, error) {
	c.t.Helper()

	r, err := c.call(typeAttrs, packetType, name)

	if err != nil {
		return attributes{}, err
	}

	a := r.attributes()

	if r.err != nil || len(r.data) > 0 {
		c.t.Fatalf("malformed attributes: %v, %d bytes left", r.err, len(r.data))
	}

	return a, nil
}

// list returns the names in a directory and how many responses that took.
func (c *client) list(name string) (map[string]attributes, int, error) {
	c.t.Helper()

	r, err := c.call(typeHandle, typeOpendir, name)

	if err != nil {
		return nil, 0, err
	}

	handle := r.string()
	defer c.do(typeClose, handle)

	result := make(map[string]attributes)

	for n := 0; ; n++ {
		r, err := c.call(typeName, typeReaddir, handle)

		if errors.Is(err, statusError(statusEOF)) {
			return result, n, nil
		}

		if err != nil {
			return nil, n, err
		}

		if len(r.data) > 128<<10 {
			c.t.Fatalf("response of %d bytes, which sshfs rejects", len(r.data))
		}

		count := r.uint32()

		if count == 0 {
			c.t.Fatal("empty response instead of the end")
		}

		for range count {
			name := r.string()
			r.string()

			if _, ok := result[name]; ok {
				c.t.Errorf("%s is listed twice", name)
			}

			result[name] = r.attributes()
		}

		if r.err != nil || len(r.data) > 0 {
			c.t.Fatalf("malformed listing: %v, %d bytes left", r.err, len(r.data))
		}
	}
}

func writeFile(t *testing.T, name, content string, mode fs.FileMode) {
	t.Helper()

	if err := os.WriteFile(name, []byte(content), mode); err != nil {
		t.Fatal(err)
	}

	// Regardless of the umask
	if err := os.Chmod(name, mode); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, name string) string {
	t.Helper()

	data, err := os.ReadFile(name)

	if err != nil {
		t.Fatal(err)
	}

	return string(data)
}

// symlink skips the test on Windows, unless it has the privilege.
func symlink(t *testing.T, target, name string) {
	t.Helper()

	if err := os.Symlink(target, name); err != nil {
		if strings.Contains(err.Error(), "privilege") {
			t.Skip(err)
		}

		t.Fatal(err)
	}
}
