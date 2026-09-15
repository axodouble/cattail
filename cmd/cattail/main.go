// Command cattail is a reverse tunnel over tailcat.
//
// Where tailcat's own serve/forward pair puts the fixed address on the side
// that owns the ports, cattail inverts it: the server holds the fixed address
// and owns no ports, and each client dials in and offers ports from its own
// machine for the server to reach.
//
//	# once, on the machine everyone connects to
//	cattail serve
//	# 🐈 cattail server listening, clients connect with:
//	#     cattail connect tcpGFwW... --name=<name> <listen:target>
//
//	# on each machine with something to expose
//	cattail connect tcpGFwW... --name=laptop 8080:3000
//
// The server then listens on 127.0.0.1:8080 and proxies every connection to
// the laptop's own localhost:3000. A mapping may also name a host the client
// can reach rather than the client itself, as "8080:192.168.1.5:3000".
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"git.jas.pe/labs/cattail/internal/cattail"
)

func main() {
	log.SetFlags(0)
	log.SetPrefix("cattail: ")

	if len(os.Args) < 2 {
		usage()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch os.Args[1] {
	case "serve":
		err = serveMain(ctx, os.Args[2:])
	case "connect":
		err = connectMain(ctx, os.Args[2:])
	case "-h", "--help", "help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "cattail: unknown subcommand %q\n\n", os.Args[1])
		usage()
	}
	if err != nil {
		log.Fatal(err)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `cattail runs a reverse tunnel over tailcat: the server holds a fixed
address, clients dial in, and the server reaches ports on the clients.

Usage:
  cattail serve   [--bind=ADDR] [--key=PATH] [--verbose]
  cattail connect [--name=NAME] [--no-retry] [--verbose] <tc-addr> <listen[:host]:target> [...]

A mapping of "8080:3000" makes the server listen on 8080 and proxy to the
client's own localhost:3000. A bare "8080" uses 8080 on both sides. Naming a
host in the middle, "8080:192.168.1.5:3000", sends it to that host instead,
reached from the client. Bracket an IPv6 host: "8080:[::1]:3000".

Run "cattail serve --help" or "cattail connect --help" for the flags.
`)
	os.Exit(2)
}

func serveMain(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("cattail serve", flag.ExitOnError)
	bind := fs.String("bind", "127.0.0.1", "address the forwarded ports listen on; use 0.0.0.0 to share them on the local network")
	keyPath := fs.String("key", cattail.DefaultKeyPath(), "path to the saved server identity, created on first run")
	verbose := fs.Bool("verbose", false, "log tailcat and mux internals too")
	rest, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return fmt.Errorf("serve takes no positional arguments, got %q", rest[0])
	}
	setVerbose(*verbose)
	return cattail.RunServer(ctx, *keyPath, *bind, log.Printf)
}

func connectMain(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("cattail connect", flag.ExitOnError)
	name := fs.String("name", defaultName(), "name this client registers under; must be unique among connected clients")
	noRetry := fs.Bool("no-retry", false, "exit when the session drops instead of reconnecting")
	verbose := fs.Bool("verbose", false, "log tailcat and mux internals too")
	rest, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(rest) < 2 {
		return fmt.Errorf("connect takes a <tc-addr> and at least one <listen[:host]:target> mapping")
	}
	reg := cattail.Register{Name: *name}
	for _, spec := range rest[1:] {
		m, err := parsePortMap(spec)
		if err != nil {
			return fmt.Errorf("mapping %q is invalid: %w", spec, err)
		}
		reg.Ports = append(reg.Ports, m)
	}
	if err := reg.Validate(); err != nil {
		return err
	}
	setVerbose(*verbose)
	return cattail.RunClient(ctx, rest[0], reg, !*noRetry, log.Printf)
}

// parseFlags parses args and returns the positional ones, accepting flags
// before, after, and between them. The flag package stops at the first
// positional argument on its own, which would make the usual
// "connect <tc-addr> --name=x 8080:80" silently read --name as a mapping.
func parseFlags(fs *flag.FlagSet, args []string) ([]string, error) {
	var positional []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return positional, nil
		}
		positional = append(positional, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

// parsePortMap parses "listen:host:target", "listen:target" for a target on
// the client's own loopback, or a bare "port" meaning the same port on both
// sides. An IPv6 host has to be bracketed, as "8080:[::1]:3000", so that its
// own colons stay unambiguous.
func parsePortMap(spec string) (cattail.PortMap, error) {
	listenStr, rest, hasColon := strings.Cut(spec, ":")
	listen, err := parsePort(listenStr)
	if err != nil {
		return cattail.PortMap{}, fmt.Errorf("listen port: %w", err)
	}
	if !hasColon {
		return cattail.PortMap{Listen: listen, Target: listen}, nil
	}

	host, targetStr := "", rest
	if strings.Contains(rest, ":") {
		host, targetStr, err = net.SplitHostPort(rest)
		if err != nil {
			return cattail.PortMap{}, fmt.Errorf("target %q: %w (bracket an IPv6 address)", rest, err)
		}
		if host == "" {
			return cattail.PortMap{}, fmt.Errorf("empty target host")
		}
	}
	target, err := parsePort(targetStr)
	if err != nil {
		return cattail.PortMap{}, fmt.Errorf("target port: %w", err)
	}
	return cattail.PortMap{Listen: listen, Host: host, Target: target}, nil
}

func parsePort(s string) (uint16, error) {
	p, err := strconv.ParseUint(s, 10, 16)
	if err != nil || p == 0 {
		return 0, fmt.Errorf("invalid port %q", s)
	}
	return uint16(p), nil
}

// defaultName names the client after its hostname, which is usually what you
// would have typed anyway.
func defaultName() string {
	h, err := os.Hostname()
	if err != nil || h == "" {
		return "client"
	}
	return h
}

// setVerbose routes tailcat's and yamux's internals to the log, or discards
// them. cattail's own lines are printed either way.
func setVerbose(verbose bool) {
	if verbose {
		cattail.SetVerbose(log.Printf)
	} else {
		cattail.SetVerbose(nil)
	}
}
