// Package forward maps cluster addresses onto local loopback aliases and keeps
// a set of port-forwards in sync with a desired state. It is shared by the
// catapult (service/pod addresses) and gateway (ingress/route hostnames)
// implementations, which differ only in how they derive that desired state.
package forward

import (
	"context"
	"crypto/md5"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net"
	"slices"
	"strconv"
	"sync"

	"github.com/adrianliechti/loop/pkg/kubernetes"
	"github.com/adrianliechti/loop/pkg/system"

	"k8s.io/streaming/pkg/httpstream"
)

// Tunnel forwards a set of ports on a dedicated loopback address to a pod.
//
// The tunnel owns its listeners for its whole lifetime. The connection to the
// API server behind them is managed by a session and is replaced as needed,
// so a dropped or failing upstream connection never closes the local ports.
type Tunnel struct {
	client kubernetes.Client

	namespace string
	name      string

	address string
	ports   map[int]int
	hosts   []string

	// dial opens the multiplexed connection to the pod; tests replace it.
	dial func() (httpstream.Connection, error)

	// dialFailed, if set, is called when the pod cannot be reached.
	dialFailed func()

	cancel    context.CancelFunc
	listeners []net.Listener
	session   *session

	done     chan struct{}
	doneOnce *sync.Once
}

// aliasIP and unaliasIP are variables so tests can run without root.
var (
	aliasIP   = system.AliasIP
	unaliasIP = system.UnaliasIP
)

func NewTunnel(client kubernetes.Client, namespace, name, address string, ports map[int]int, hosts []string) *Tunnel {
	t := &Tunnel{
		client: client,

		namespace: namespace,
		name:      name,

		address: address,
		ports:   ports,
		hosts:   hosts,
	}

	t.dial = t.dialPod

	return t
}

func (t *Tunnel) Address() string {
	return t.address
}

func (t *Tunnel) Hosts() []string {
	return t.hosts
}

// AddHost registers an additional hostname resolving to this tunnel's address.
func (t *Tunnel) AddHost(host string) {
	t.hosts = append(t.hosts, host)
}

func (t *Tunnel) dialPod() (httpstream.Connection, error) {
	dialer, err := t.client.PodDialer(t.namespace, t.name)

	if err != nil {
		return nil, err
	}

	conn, _, err := dialer.Dial(portForwardProtocol)

	return conn, err
}

// Start aliases the address and opens a listener for every port. The upstream
// connection is dialed lazily, by the first local connection.
func (t *Tunnel) Start(ctx context.Context) error {
	t.Stop()

	// A replaced tunnel hands its address over without removing the alias, so
	// it may still be configured; only add it when it is missing.
	if !hasAddress(t.address) {
		if err := aliasIP(ctx, t.address); err != nil {
			return err
		}
	}

	if err := t.start(ctx); err != nil {
		// Stop has nothing to clean up for a tunnel that never started.
		return errors.Join(err, unaliasIP(context.WithoutCancel(ctx), t.address))
	}

	return nil
}

func (t *Tunnel) start(ctx context.Context) error {
	listeners := make([]net.Listener, 0, len(t.ports))

	for _, local := range slices.Sorted(maps.Keys(t.ports)) {
		l, err := net.Listen("tcp", net.JoinHostPort(t.address, strconv.Itoa(local)))

		if err != nil {
			for _, l := range listeners {
				l.Close()
			}

			return err
		}

		listeners = append(listeners, l)
	}

	dial := func() (httpstream.Connection, error) {
		conn, err := t.dial()

		if err != nil && t.dialFailed != nil {
			t.dialFailed()
		}

		return conn, err
	}

	sess := newSession(dial, slog.Default().With("namespace", t.namespace, "pod", t.name, "address", t.address))

	listenCtx, cancel := context.WithCancel(ctx)

	t.cancel = cancel
	t.listeners = listeners
	t.session = sess
	t.done = make(chan struct{})
	t.doneOnce = &sync.Once{}

	done, doneOnce := t.done, t.doneOnce

	for _, l := range listeners {
		_, port, _ := net.SplitHostPort(l.Addr().String())
		local, _ := strconv.Atoi(port)

		go t.accept(listenCtx, l, sess, t.ports[local], func() {
			doneOnce.Do(func() { close(done) })
		})
	}

	// The parent context ending means the whole registry is shutting down:
	// cut any connections a handed-off tunnel is still draining.
	go func() {
		select {
		case <-ctx.Done():
			sess.close()
		case <-sess.finished:
		}
	}()

	return nil
}

func (t *Tunnel) accept(ctx context.Context, l net.Listener, sess *session, remote int, failed func()) {
	for {
		conn, err := l.Accept()

		if err != nil {
			// Closed by Stop or handOff: the expected way out.
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}

			slog.Error("tunnel listener failed", "address", t.address, "error", err)
			failed()

			return
		}

		go sess.serve(conn, remote)
	}
}

// Stop closes the listeners, cuts every connection and removes the alias.
func (t *Tunnel) Stop() error {
	if !t.closeListeners() {
		return nil
	}

	t.session.close()

	return unaliasIP(context.Background(), t.address)
}

// handOff closes the listeners so a successor tunnel can bind the same
// address, but keeps the alias and lets running connections finish on the
// old pod instead of cutting them.
func (t *Tunnel) handOff() {
	if !t.closeListeners() {
		return
	}

	t.session.drain()
}

func (t *Tunnel) closeListeners() bool {
	if t.cancel == nil {
		return false
	}

	t.cancel()
	t.cancel = nil

	for _, l := range t.listeners {
		l.Close()
	}

	t.listeners = nil

	return true
}

func hasAddress(address string) bool {
	ip := net.ParseIP(address)

	addrs, err := net.InterfaceAddrs()

	if err != nil || ip == nil {
		return false
	}

	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
			return true
		}
	}

	return false
}

// equivalent reports whether two tunnels target the same workload with the
// same hosts and port mappings — i.e. whether the running goroutine is still
// correct for the new desired state.
func (t *Tunnel) equivalent(o *Tunnel) bool {
	select {
	case <-t.done:
		return false
	default:
	}

	if t.namespace != o.namespace || t.name != o.name {
		return false
	}

	if !maps.Equal(t.ports, o.ports) {
		return false
	}

	a := slices.Clone(t.hosts)
	b := slices.Clone(o.hosts)
	slices.Sort(a)
	slices.Sort(b)

	return slices.Equal(a, b)
}

// MapAddress derives a stable loopback address for a cluster address. group
// must be 0 or 1 and partitions the space so that, for example, catapult and
// gateway tunnels can never collide on the same alias.
//
// 127.0.0.0/8 leaves 24 bits to work with. The group takes the top bit of the
// second octet and the remaining 23 come from the digest; spending a whole
// octet on the group instead would leave only 16, which starts colliding at a
// few hundred addresses — well inside what a cluster-wide connect produces, and
// a collision silently costs one of the two services its hosts entries.
func MapAddress(group byte, address string) string {
	h := md5.New()
	io.WriteString(h, address)

	addr := h.Sum(nil)[:4]
	addr[0] = 127
	addr[1] = addr[1]&0x7f | (group&0x01)<<7

	return net.IP(addr).String()
}
