// Package cattail implements a reverse tunnel over tailcat.
//
// Traffic runs the opposite way from tailcat's own forward/serve pair. There,
// the client listens locally and dials the server, so the fixed tailcat
// address belongs to the side that owns the ports. Here the server holds the
// fixed address and owns no ports: each client dials in once and offers ports
// from its own machine, which the server then reaches.
//
// tailcat cannot invert this on its own. Server exposes only OnTCP handlers
// and Client only Dial, so connections can physically travel in one direction.
// The inversion happens a layer up: the two ends run yamux over the single
// client-initiated connection with the roles reversed, and the server
// multiplexes streams out to the client.
package cattail

import (
	"context"
	"fmt"
	"log"
	"net"
	"sync"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/tailscale/tailcat"
)

// This file holds both halves of the tunnel. Neither knows anything about
// tailcat beyond ProxyConns, a pure helper over net.Conn: they take an
// already-connected net.Conn, so the whole tunnel can be exercised over a
// loopback pair in tests.
//
// Traffic runs the opposite way from tailcat's own forward/serve pair. There,
// the client listens locally and dials the server. Here the client dials in
// once, and the two ends then run yamux over that single connection with the
// roles reversed: the server multiplexes streams *out* to the client.

type Logf func(format string, args ...any)

// debugf carries tailcat's and yamux's internal logging. It is silent unless
// SetVerbose turns it on.
var debugf Logf = func(string, ...any) {}

// SetVerbose decides whether tailcat's and yamux's internal logging is shown.
// cattail's own lines are always printed; only the internals they would
// otherwise be buried in are gated. It must be called before RunServer or
// RunClient.
func SetVerbose(out Logf) {
	if out == nil {
		out = func(string, ...any) {}
	}
	debugf = out
}

// dialFunc opens a connection to one of the targets the client offered,
// addressed on the client's own network.
type dialFunc func(addr string) (net.Conn, error)

// RejectedError reports that the server refused the registration. It is not
// worth retrying: the name or a port is taken, or the offer was malformed.
type RejectedError struct{ Reason string }

func (e *RejectedError) Error() string { return "server rejected registration: " + e.Reason }

func yamuxConfig() *yamux.Config {
	cfg := yamux.DefaultConfig()
	// Route yamux's own chatter through debugf instead of stderr.
	cfg.Logger = log.New(logWriter{debugf}, "", 0)
	cfg.LogOutput = nil
	return cfg
}

type logWriter struct{ logf Logf }

func (w logWriter) Write(p []byte) (int, error) {
	w.logf("%s", string(p))
	return len(p), nil
}

// ---------------------------------------------------------------- client side

// RunAgent registers reg over conn and then serves the streams the server
// opens, until the session ends or ctx is cancelled. It always returns a
// non-nil error describing why the session ended.
//
// It takes ownership of conn for the duration: cancelling ctx closes conn,
// which is the only thing that unblocks the AcceptStream loop below.
func RunAgent(ctx context.Context, conn net.Conn, reg Register, dial dialFunc, logf Logf) error {
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()

	if err := writeFrame(conn, reg); err != nil {
		return fmt.Errorf("sending registration: %w", err)
	}
	var reply RegisterReply
	if err := readFrame(conn, &reply); err != nil {
		return fmt.Errorf("reading registration reply: %w", err)
	}
	if !reply.OK {
		return &RejectedError{Reason: reply.Error}
	}

	// Resolve listen -> target locally, so a stream can only ever reach a
	// destination we actually offered.
	targets := make(map[uint16]PortMap, len(reg.Ports))
	for _, p := range reg.Ports {
		targets[p.Listen] = p
	}

	sess, err := yamux.Server(conn, yamuxConfig())
	if err != nil {
		return fmt.Errorf("starting mux: %w", err)
	}
	defer sess.Close()

	for _, p := range reg.Ports {
		logf("exposing %s as the server's :%d", p.Dest(), p.Listen)
	}
	for {
		stream, err := sess.AcceptStream()
		if err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("session ended: %w", ctx.Err())
			}
			return fmt.Errorf("session ended: %w", err)
		}
		go serveStream(stream, targets, dial, logf)
	}
}

func serveStream(stream *yamux.Stream, targets map[uint16]PortMap, dial dialFunc, logf Logf) {
	listen, err := readPort(stream)
	if err != nil {
		stream.Close()
		return
	}
	target, ok := targets[listen]
	if !ok {
		// The server asked for a port we never offered.
		logf("refusing a stream for unoffered port %d", listen)
		stream.Close()
		return
	}
	local, err := dial(target.Dest())
	if err != nil {
		logf("dialing %s: %v", target.Dest(), err)
		stream.Close()
		return
	}
	tailcat.ProxyConns(stream, local)
}

// dialTarget is the production dialFunc: it reaches a service on the client's
// own machine, or on another host the client named in its offer.
func dialTarget(addr string) (net.Conn, error) {
	return net.DialTimeout("tcp", addr, 10*time.Second)
}

// ---------------------------------------------------------------- server side

// Registry tracks the connected clients and the local listeners opened on
// their behalf. Its zero value is not usable; call NewRegistry.
type Registry struct {
	bind string
	logf Logf

	mu    sync.Mutex
	names map[string]bool   // client name -> connected
	ports map[uint16]string // listen port -> owning client name
}

// NewRegistry returns a Registry whose listeners bind to the given address.
func NewRegistry(bind string, logf Logf) *Registry {
	return &Registry{
		bind:  bind,
		logf:  logf,
		names: make(map[string]bool),
		ports: make(map[uint16]string),
	}
}

// Serve handles one client connection start to finish: it reads the
// registration, opens the requested listeners, and runs until the session
// ends, at which point every listener is closed and every claim released.
// It takes ownership of conn.
func (r *Registry) Serve(conn net.Conn) {
	defer conn.Close()

	var reg Register
	if err := readFrame(conn, &reg); err != nil {
		r.logf("reading registration: %v", err)
		return
	}
	if err := reg.Validate(); err != nil {
		r.reject(conn, err.Error())
		return
	}
	if err := r.claim(&reg); err != nil {
		r.logf("%s: %v", reg.Name, err)
		r.reject(conn, err.Error())
		return
	}
	defer r.release(&reg)

	// Bind before replying, so a bind failure is reported to the client
	// rather than silently dropping its traffic.
	listeners, err := r.listen(&reg)
	if err != nil {
		r.logf("%s: %v", reg.Name, err)
		r.reject(conn, err.Error())
		return
	}
	defer func() {
		for _, ln := range listeners {
			ln.Close()
		}
	}()

	if err := writeFrame(conn, RegisterReply{OK: true}); err != nil {
		r.logf("%s: sending registration reply: %v", reg.Name, err)
		return
	}

	sess, err := yamux.Client(conn, yamuxConfig())
	if err != nil {
		r.logf("%s: starting mux: %v", reg.Name, err)
		return
	}
	defer sess.Close()

	// Accept only once the mux is up; anything that arrived in the meantime
	// waits in the listen backlog.
	for port, ln := range listeners {
		r.logf("%s: listening on %s -> its %s", reg.Name, ln.Addr(), reg.dest(port))
		go r.acceptLoop(ln, port, sess, reg.Name)
	}

	<-sess.CloseChan()
	r.logf("%s: disconnected", reg.Name)
}

// dest describes, for the log, where the client sends a connection that
// arrives on the given listen port. The server only ever prints it: the
// address is resolved and dialled on the client's side.
func (reg *Register) dest(listen uint16) string {
	for _, p := range reg.Ports {
		if p.Listen == listen {
			return p.Dest()
		}
	}
	return "?"
}

func (r *Registry) reject(conn net.Conn, reason string) {
	_ = writeFrame(conn, RegisterReply{OK: false, Error: reason})
}

// claim reserves the client's name and every listen port it asked for, or
// reserves nothing at all.
func (r *Registry) claim(reg *Register) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.names[reg.Name] {
		return fmt.Errorf("a client named %q is already connected", reg.Name)
	}
	for _, p := range reg.Ports {
		if owner, taken := r.ports[p.Listen]; taken {
			return fmt.Errorf("port %d is already held by %q", p.Listen, owner)
		}
	}
	r.names[reg.Name] = true
	for _, p := range reg.Ports {
		r.ports[p.Listen] = reg.Name
	}
	return nil
}

func (r *Registry) release(reg *Register) {
	r.mu.Lock()
	defer r.mu.Unlock()

	delete(r.names, reg.Name)
	for _, p := range reg.Ports {
		if r.ports[p.Listen] == reg.Name {
			delete(r.ports, p.Listen)
		}
	}
}

// listen opens every requested listener, or none of them.
func (r *Registry) listen(reg *Register) (map[uint16]net.Listener, error) {
	listeners := make(map[uint16]net.Listener, len(reg.Ports))
	for _, p := range reg.Ports {
		addr := net.JoinHostPort(r.bind, fmt.Sprint(p.Listen))
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			for _, open := range listeners {
				open.Close()
			}
			return nil, fmt.Errorf("listening on %s: %w", addr, err)
		}
		listeners[p.Listen] = ln
	}
	return listeners, nil
}

// acceptLoop proxies each connection arriving on ln into a fresh stream on
// the client's session. It returns when ln is closed.
func (r *Registry) acceptLoop(ln net.Listener, listen uint16, sess *yamux.Session, name string) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			stream, err := sess.OpenStream()
			if err != nil {
				r.logf("%s: opening a stream for :%d: %v", name, listen, err)
				conn.Close()
				return
			}
			if err := writePort(stream, listen); err != nil {
				r.logf("%s: sending the stream header for :%d: %v", name, listen, err)
				stream.Close()
				conn.Close()
				return
			}
			tailcat.ProxyConns(conn, stream)
		}()
	}
}
