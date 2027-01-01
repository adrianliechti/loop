// Package sshtest provides an SSH server for tests. Like the one of a
// loop-tunnel container, it lets everyone in, runs commands and forwards
// connections.
package sshtest

import (
	"crypto/ed25519"
	"io"
	"net"
	"sync"
	"testing"

	"golang.org/x/crypto/ssh"
)

// Exec handles a command. It returns the exit code.
type Exec func(command string, stdin io.Reader, stdout, stderr io.Writer) uint32

// Start serves a single client and returns its end of the connection.
func Start(t testing.TB, exec Exec) net.Conn {
	t.Helper()

	l, err := net.Listen("tcp", "127.0.0.1:0")

	if err != nil {
		t.Fatal(err)
	}

	defer l.Close()

	client, err := net.Dial("tcp", l.Addr().String())

	if err != nil {
		t.Fatal(err)
	}

	server, err := l.Accept()

	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		client.Close()
		server.Close()
	})

	go Serve(server, exec)

	return client
}

// Serve handles a connection until it ends.
func Serve(conn net.Conn, exec Exec) error {
	signer, err := ssh.NewSignerFromKey(ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)))

	if err != nil {
		return err
	}

	config := &ssh.ServerConfig{NoClientAuth: true}
	config.AddHostKey(signer)

	c, channels, requests, err := ssh.NewServerConn(conn, config)

	if err != nil {
		return err
	}

	go ssh.DiscardRequests(requests)

	for ch := range channels {
		switch ch.ChannelType() {
		case "session":
			go session(ch, exec)
		case "direct-tcpip":
			go forward(ch)
		default:
			ch.Reject(ssh.UnknownChannelType, "unknown channel type")
		}
	}

	return c.Wait()
}

func session(newChannel ssh.NewChannel, exec Exec) {
	ch, requests, err := newChannel.Accept()

	if err != nil {
		return
	}

	for r := range requests {
		if r.Type != "exec" || exec == nil {
			r.Reply(false, nil)
			continue
		}

		var payload struct{ Command string }

		ssh.Unmarshal(r.Payload, &payload)
		r.Reply(true, nil)

		go func() {
			code := exec(payload.Command, ch, ch, ch.Stderr())

			ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Code uint32 }{code}))
			ch.Close()
		}()
	}
}

func forward(newChannel ssh.NewChannel) {
	var target struct {
		Host string
		Port uint32

		OriginHost string
		OriginPort uint32
	}

	ssh.Unmarshal(newChannel.ExtraData(), &target)

	conn, err := net.DialTCP("tcp", nil, &net.TCPAddr{IP: net.ParseIP(target.Host), Port: int(target.Port)})

	if err != nil {
		newChannel.Reject(ssh.ConnectionFailed, err.Error())
		return
	}

	defer conn.Close()

	ch, requests, err := newChannel.Accept()

	if err != nil {
		return
	}

	defer ch.Close()

	go ssh.DiscardRequests(requests)

	var wg sync.WaitGroup

	wg.Go(func() {
		io.Copy(conn, ch)
		conn.CloseWrite()
	})

	wg.Go(func() {
		io.Copy(ch, conn)
		ch.CloseWrite()
	})

	wg.Wait()
}
