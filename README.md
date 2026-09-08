# cattail

A reverse tunnel over [tailcat](https://github.com/tailscale/tailcat): the
server holds a fixed address and owns no ports, clients dial in and offer
ports from their own machines, and the server reaches them.

## Why

tailcat's own `serve`/`forward` pair puts the fixed address on the side that
owns the ports:

```
tailcat forward  ──dials──▶  tailcat serve  ──▶  the server's localhost:3000
   (listens locally)          (fixed address)
```

cattail turns that around, which is what you want when the machine with the
service is the one behind NAT, and the machine everyone can reach is the one
with the stable address:

```
cattail serve  ◀──dials──  cattail connect  ──▶  the client's localhost:3000
 (fixed address,            (offers ports)
  listens locally)
```

## Usage

On the machine everyone connects to, once:

```console
$ cattail serve
# 🐈 cattail server listening, clients connect with:
#
#     cattail connect tcpGFwWCDJ_vIaW… --name=<name> <listen:target>
#
# Forwarded ports bind to 127.0.0.1. Anyone with this address may expose ports here.
```

The address is derived from a key saved on first run, so it is byte-identical
on every restart. Hand it to each client:

```console
$ cattail connect tcpGFwWCDJ_vIaW… --name=laptop 8080:3000
cattail: connected as "laptop"
cattail: exposing localhost:3000 as the server's :8080
```

The server now listens on `127.0.0.1:8080` and proxies every connection to the
laptop's own `localhost:3000`. A mapping of `8080:3000` means *server 8080 →
client 3000*; a bare `8080` uses 8080 on both sides. Several mappings and
several clients work at once, each client under its own `--name`.

```
cattail serve   [--bind=ADDR] [--key=PATH] [--verbose]
cattail connect [--name=NAME] [--no-retry] [--verbose] <tc-addr> <listen[:target]> [...]
```

Forwarded ports bind to `127.0.0.1` unless `--bind=0.0.0.0` says otherwise.

## How it works

tailcat cannot invert this on its own. `tailcat.Server` exposes only `OnTCP`
handlers and `tailcat.Client` only `Dial`, so connections can physically
travel in one direction: client to server. The inversion happens one layer up.

The client dials the server once, on a single control port. After a
length-prefixed registration exchange, both ends run
[yamux](https://github.com/hashicorp/yamux) over that *same* connection with
the roles reversed — `yamux.Client` on the cattail server, so it is the side
that opens streams:

```
[server host]                          [client host]
 tailcat.Server (fixed addr)  ◀── dials ──  tailcat.Client
        │                                        │
   yamux.Client  ═══ mux over that 1 conn ═══ yamux.Server
        │                                        │
 net.Listen(:8080)                       net.Dial(localhost:3000)
```

Each stream carries the *listen* port as a two-byte header. The client maps
that back to one of its own targets, so the server never names a port on the
client's machine and can only reach ports the client explicitly offered.

## Security

There is no authentication beyond the address itself. Knowing the tailcat
address is the capability — it embeds a WireGuard pre-shared key, so treat it
as a secret. Anyone holding it can make the server bind local ports, so under
`--bind=0.0.0.0` they can publish their own service on the server's network.
`tailcat.Server` has an `AllowedClients` allowlist if you later want one.

## Docker

`examples/server/` and `examples/client/` are two compose files, because that
is how this is actually deployed: the server on the machine everyone can
reach, the client next to whatever it exposes.

```console
$ cd examples/server && docker compose up -d
$ docker compose logs cattail | grep 'cattail connect'
```

Then, on the other machine:

```console
$ cd examples/client
$ cp .env.example .env   # paste the address into it
$ docker compose up -d
```

Two things about the server side. Its identity lives in a named volume — the
address is derived from that key, so losing the volume means handing every
client a new address. And the ports it publishes have to be listed by hand:
clients choose their listen ports at runtime, so there is nothing for compose
to derive the list from.

One thing about the client side. cattail dials its *own* loopback to reach a
target, so a containerised client must share a network namespace with the
service it exposes (`network_mode: service:web` in the example). A plain
sibling service, reachable only as `web:80`, is invisible to it.

## Layout

```
cmd/cattail/       the CLI
internal/cattail/  protocol.go  framing and the registration types
                   tunnel.go    both halves of the tunnel, over a plain net.Conn
                   server.go    tailcat server wiring and key persistence
                   client.go    tailcat client wiring and the reconnect loop
examples/          server and client compose files
```

`tunnel.go` takes an already-connected `net.Conn`, so the whole tunnel is
tested over a loopback pair with no DERP and no network.

## Building

```console
$ go build ./cmd/cattail
$ go test -race ./...
```
