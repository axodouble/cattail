package cattail

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
)

// safeLogf returns a logger that goes quiet once the test finishes, so a
// straggling goroutine can't panic on a t.Logf after completion.
func safeLogf(t *testing.T) Logf {
	var mu sync.Mutex
	done := false
	t.Cleanup(func() {
		mu.Lock()
		done = true
		mu.Unlock()
	})
	return func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		if !done {
			t.Logf(format, args...)
		}
	}
}

// connPair returns two connected TCP conns. Real sockets rather than
// net.Pipe, since yamux expects a buffered, asynchronous transport.
func connPair(t *testing.T) (a, b net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	type res struct {
		c   net.Conn
		err error
	}
	ch := make(chan res, 1)
	go func() {
		c, err := ln.Accept()
		ch <- res{c, err}
	}()
	a, err = net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	r := <-ch
	if r.err != nil {
		t.Fatal(r.err)
	}
	t.Cleanup(func() { a.Close(); r.c.Close() })
	return a, r.c
}

// freePort returns a port number that was free a moment ago. Registrations
// name their listen ports explicitly, so tests have to pick one.
func freePort(t *testing.T) uint16 {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := uint16(ln.Addr().(*net.TCPAddr).Port)
	ln.Close()
	return port
}

// echoServer starts a TCP server that echoes each connection back, honouring
// half-close, and returns its port.
func echoServer(t *testing.T) uint16 {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				io.Copy(c, c)
			}()
		}
	}()
	return uint16(ln.Addr().(*net.TCPAddr).Port)
}

// connectTo attaches a client to an existing Registry over a conn pair and
// returns a channel carrying the agent's exit error. Conflict tests need
// several clients on the *same* registry.
func connectTo(t *testing.T, r *Registry, reg Register) <-chan error {
	t.Helper()
	return connectToWith(t, r, reg, dialTarget)
}

// connectToWith is connectTo with the client's dialer replaced, for tests
// about which address the client reaches for.
func connectToWith(t *testing.T, r *Registry, reg Register, dial dialFunc) <-chan error {
	t.Helper()
	lg := safeLogf(t)
	ctx := t.Context()
	serverConn, clientConn := connPair(t)

	served := make(chan struct{})
	go func() {
		defer close(served)
		r.Serve(serverConn)
	}()
	t.Cleanup(func() {
		serverConn.Close()
		<-served
	})

	agentErr := make(chan error, 1)
	go func() {
		agentErr <- RunAgent(ctx, clientConn, reg, dial, lg)
	}()
	return agentErr
}

// startTunnel is connectTo against a fresh single-client Registry.
func startTunnel(t *testing.T, bind string, reg Register) (*Registry, <-chan error) {
	t.Helper()
	r := NewRegistry(bind, safeLogf(t))
	return r, connectTo(t, r, reg)
}

// dialThrough waits for the server's listener to come up, then connects to it.
func dialThrough(t *testing.T, port uint16) net.Conn {
	t.Helper()
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	deadline := time.Now().Add(5 * time.Second)
	for {
		c, err := net.Dial("tcp", addr)
		if err == nil {
			t.Cleanup(func() { c.Close() })
			return c
		}
		if time.Now().After(deadline) {
			t.Fatalf("dialing %s: %v", addr, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestTunnelEndToEnd is the whole point: a connection made to the server
// comes out of a port on the client.
func TestTunnelEndToEnd(t *testing.T) {
	target := echoServer(t)
	listen := freePort(t)
	startTunnel(t, "127.0.0.1", Register{
		Name:  "laptop",
		Ports: []PortMap{{Listen: listen, Target: target}},
	})

	conn := dialThrough(t, listen)
	const msg = "traffic flowing server -> client"
	if _, err := io.WriteString(conn, msg); err != nil {
		t.Fatal(err)
	}
	// Half-close, so the echo server sees EOF and we can read to the end.
	conn.(*net.TCPConn).CloseWrite()

	got, err := io.ReadAll(conn)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != msg {
		t.Errorf("read %q through the tunnel, want %q", got, msg)
	}
}

func TestTunnelConcurrentConnections(t *testing.T) {
	target := echoServer(t)
	listen := freePort(t)
	startTunnel(t, "127.0.0.1", Register{
		Name:  "laptop",
		Ports: []PortMap{{Listen: listen, Target: target}},
	})
	dialThrough(t, listen).Close() // wait for the listener

	const n = 25
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", listen))
			if err != nil {
				errs <- err
				return
			}
			defer c.Close()
			want := fmt.Sprintf("connection %d", i)
			if _, err := io.WriteString(c, want); err != nil {
				errs <- err
				return
			}
			c.(*net.TCPConn).CloseWrite()
			got, err := io.ReadAll(c)
			if err != nil {
				errs <- err
				return
			}
			if string(got) != want {
				errs <- fmt.Errorf("got %q, want %q", got, want)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

// TestTunnelMultiplePorts checks that one session can carry several mappings
// and that each stream reaches the right target.
func TestTunnelMultiplePorts(t *testing.T) {
	a, b := echoServer(t), echoServer(t)
	la, lb := freePort(t), freePort(t)
	startTunnel(t, "127.0.0.1", Register{
		Name: "laptop",
		Ports: []PortMap{
			{Listen: la, Target: a},
			{Listen: lb, Target: b},
		},
	})
	for _, listen := range []uint16{la, lb} {
		conn := dialThrough(t, listen)
		want := fmt.Sprintf("port %d", listen)
		io.WriteString(conn, want)
		conn.(*net.TCPConn).CloseWrite()
		got, err := io.ReadAll(conn)
		if err != nil {
			t.Fatalf("port %d: %v", listen, err)
		}
		if string(got) != want {
			t.Errorf("port %d: got %q, want %q", listen, got, want)
		}
	}
}

// TestTunnelDialsTheOfferedHost checks the third field of a mapping: a target
// on some other host the client can reach, rather than on the client itself.
// The dialer is stubbed because the test machine has no nas.lan, but it is
// the real one's argument that is asserted on.
func TestTunnelDialsTheOfferedHost(t *testing.T) {
	echo := echoServer(t)
	listen := freePort(t)

	dialed := make(chan string, 1)
	dial := func(addr string) (net.Conn, error) {
		select {
		case dialed <- addr:
		default:
		}
		// Stand in for the route to nas.lan that a real network would have.
		return net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", echo))
	}
	r := NewRegistry("127.0.0.1", safeLogf(t))
	connectToWith(t, r, Register{
		Name:  "laptop",
		Ports: []PortMap{{Listen: listen, Host: "nas.lan", Target: 3000}},
	}, dial)

	conn := dialThrough(t, listen)
	const msg = "out to another host on the client's network"
	io.WriteString(conn, msg)
	conn.(*net.TCPConn).CloseWrite()
	got, err := io.ReadAll(conn)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != msg {
		t.Errorf("read %q through the tunnel, want %q", got, msg)
	}
	select {
	case addr := <-dialed:
		if addr != "nas.lan:3000" {
			t.Errorf("the client dialled %q, want %q", addr, "nas.lan:3000")
		}
	default:
		t.Error("the client never dialled a target")
	}
}

// TestTunnelHostlessMappingStaysOnLoopback pins the default: a mapping with no
// host reaches the client's own machine, not whatever the server might name.
func TestTunnelHostlessMappingStaysOnLoopback(t *testing.T) {
	target := echoServer(t)
	listen := freePort(t)

	dialed := make(chan string, 1)
	dial := func(addr string) (net.Conn, error) {
		select {
		case dialed <- addr:
		default:
		}
		return dialTarget(addr)
	}
	r := NewRegistry("127.0.0.1", safeLogf(t))
	connectToWith(t, r, Register{
		Name:  "laptop",
		Ports: []PortMap{{Listen: listen, Target: target}},
	}, dial)
	dialThrough(t, listen).Close()

	select {
	case addr := <-dialed:
		if want := fmt.Sprintf("127.0.0.1:%d", target); addr != want {
			t.Errorf("the client dialled %q, want %q", addr, want)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the client to dial")
	}
}

func TestTunnelRejectsDuplicateName(t *testing.T) {
	target := echoServer(t)
	first, second := freePort(t), freePort(t)
	r, _ := startTunnel(t, "127.0.0.1", Register{
		Name:  "laptop",
		Ports: []PortMap{{Listen: first, Target: target}},
	})
	dialThrough(t, first).Close() // the first client is fully registered

	errCh := connectTo(t, r, Register{
		Name:  "laptop",
		Ports: []PortMap{{Listen: second, Target: target}},
	})
	assertRejected(t, errCh, "already connected")
}

func TestTunnelRejectsClaimedPort(t *testing.T) {
	target := echoServer(t)
	listen := freePort(t)
	r, _ := startTunnel(t, "127.0.0.1", Register{
		Name:  "laptop",
		Ports: []PortMap{{Listen: listen, Target: target}},
	})
	dialThrough(t, listen).Close()

	errCh := connectTo(t, r, Register{
		Name:  "nas",
		Ports: []PortMap{{Listen: listen, Target: target}},
	})
	assertRejected(t, errCh, "already held by")
}

func TestTunnelRejectsInvalidRegistration(t *testing.T) {
	_, errCh := startTunnel(t, "127.0.0.1", Register{Name: "", Ports: []PortMap{{Listen: 1, Target: 2}}})
	assertRejected(t, errCh, "empty client name")
}

// TestTunnelRejectsUnbindablePort checks that a bind failure is reported to
// the client rather than swallowed.
func TestTunnelRejectsUnbindablePort(t *testing.T) {
	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	port := uint16(held.Addr().(*net.TCPAddr).Port)

	_, errCh := startTunnel(t, "127.0.0.1", Register{
		Name:  "laptop",
		Ports: []PortMap{{Listen: port, Target: echoServer(t)}},
	})
	assertRejected(t, errCh, "listening on")
}

// TestTunnelReleasesPortsOnDisconnect checks that a dead session frees its
// name and ports for the next client.
func TestTunnelReleasesPortsOnDisconnect(t *testing.T) {
	target := echoServer(t)
	listen := freePort(t)
	lg := safeLogf(t)
	r := NewRegistry("127.0.0.1", lg)
	reg := Register{Name: "laptop", Ports: []PortMap{{Listen: listen, Target: target}}}

	// First session, then hang up.
	serverConn, clientConn := connPair(t)
	served := make(chan struct{})
	go func() { defer close(served); r.Serve(serverConn) }()
	agentErr := make(chan error, 1)
	go func() { agentErr <- RunAgent(t.Context(), clientConn, reg, dialTarget, lg) }()
	dialThrough(t, listen).Close()
	clientConn.Close()
	<-served
	<-agentErr

	// The claims must be gone.
	r.mu.Lock()
	names, ports := len(r.names), len(r.ports)
	r.mu.Unlock()
	if names != 0 || ports != 0 {
		t.Fatalf("after disconnect: %d names and %d ports still claimed, want 0 and 0", names, ports)
	}

	// The same name and port must be reusable, and actually work.
	connectTo(t, r, reg)
	conn := dialThrough(t, listen)
	const msg = "reconnected"
	io.WriteString(conn, msg)
	conn.(*net.TCPConn).CloseWrite()
	got, err := io.ReadAll(conn)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != msg {
		t.Errorf("after reconnect got %q, want %q", got, msg)
	}
}

// TestTunnelTargetDialFailure checks that a target the client can't reach
// fails just that connection, leaving the tunnel usable.
func TestTunnelTargetDialFailure(t *testing.T) {
	dead := freePort(t) // nothing is listening there
	good := echoServer(t)
	deadListen, goodListen := freePort(t), freePort(t)
	startTunnel(t, "127.0.0.1", Register{
		Name: "laptop",
		Ports: []PortMap{
			{Listen: deadListen, Target: dead},
			{Listen: goodListen, Target: good},
		},
	})

	conn := dialThrough(t, deadListen)
	conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	if n, err := conn.Read(make([]byte, 1)); err == nil {
		t.Fatalf("read %d bytes from a connection to a dead target, want an error", n)
	}

	// The session must still be good.
	still := dialThrough(t, goodListen)
	const msg = "still up"
	io.WriteString(still, msg)
	still.(*net.TCPConn).CloseWrite()
	got, err := io.ReadAll(still)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != msg {
		t.Errorf("got %q, want %q", got, msg)
	}
}

// TestAgentRefusesUnofferedPort drives the mux directly to check that the
// agent will not dial a port it never advertised, whatever the server asks
// for. This is the client's only protection given there is no auth.
func TestAgentRefusesUnofferedPort(t *testing.T) {
	secret := echoServer(t) // running locally, but never offered
	offered := echoServer(t)
	lg := safeLogf(t)

	serverConn, clientConn := connPair(t)
	agentErr := make(chan error, 1)
	go func() {
		agentErr <- RunAgent(t.Context(), clientConn, Register{
			Name:  "laptop",
			Ports: []PortMap{{Listen: 1111, Target: offered}},
		}, dialTarget, lg)
	}()

	// Play the server by hand: accept the registration, then open a stream
	// naming a listen port the client never offered.
	var reg Register
	if err := readFrame(serverConn, &reg); err != nil {
		t.Fatal(err)
	}
	if err := writeFrame(serverConn, RegisterReply{OK: true}); err != nil {
		t.Fatal(err)
	}
	sess, err := yamux.Client(serverConn, yamuxConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	stream, err := sess.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	if err := writePort(stream, uint16(secret)); err != nil {
		t.Fatal(err)
	}
	stream.SetReadDeadline(time.Now().Add(10 * time.Second))
	if n, err := stream.Read(make([]byte, 1)); err == nil {
		t.Fatalf("read %d bytes from an unoffered port, want the stream closed", n)
	}

	// The offered port must still work over the same session.
	ok, err := sess.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	if err := writePort(ok, 1111); err != nil {
		t.Fatal(err)
	}
	const msg = "offered ports still work"
	io.WriteString(ok, msg)
	ok.Close() // half-close: FIN, reads still work
	got, err := io.ReadAll(ok)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != msg {
		t.Errorf("got %q, want %q", got, msg)
	}
}

// TestAgentStopsOnContextCancel is what Ctrl+C depends on: the agent blocks in
// AcceptStream for the life of the session, so cancellation has to reach the
// connection underneath it or the process never exits.
func TestAgentStopsOnContextCancel(t *testing.T) {
	target := echoServer(t)
	listen := freePort(t)
	lg := safeLogf(t)
	r := NewRegistry("127.0.0.1", lg)

	serverConn, clientConn := connPair(t)
	served := make(chan struct{})
	go func() { defer close(served); r.Serve(serverConn) }()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	agentErr := make(chan error, 1)
	go func() {
		agentErr <- RunAgent(ctx, clientConn, Register{
			Name:  "laptop",
			Ports: []PortMap{{Listen: listen, Target: target}},
		}, dialTarget, lg)
	}()
	dialThrough(t, listen).Close() // the session is fully up

	cancel()
	select {
	case <-agentErr:
	case <-time.After(10 * time.Second):
		t.Fatal("the agent is still running 10s after its context was cancelled")
	}
}

func assertRejected(t *testing.T, errCh <-chan error, want string) {
	t.Helper()
	select {
	case err := <-errCh:
		var rejected *RejectedError
		if !errors.As(err, &rejected) {
			t.Fatalf("got error %v (%T), want a *RejectedError", err, err)
		}
		if !strings.Contains(rejected.Reason, want) {
			t.Errorf("rejection reason is %q, want it to contain %q", rejected.Reason, want)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the registration to be rejected")
	}
}
