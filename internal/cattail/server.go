package cattail

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/tailscale/tailcat"
	"tailscale.com/types/logger"
	"tailscale.com/wgengine/filter/filtertype"
)

// RunServer starts the tailcat server, prints its address, and serves
// registrations until the process is stopped.
func RunServer(ctx context.Context, keyPath, bind string, logf Logf) error {
	k, addr, err := loadOrCreateKey(ctx, keyPath, logf)
	if err != nil {
		return err
	}

	reg := NewRegistry(bind, logf)
	s := &tailcat.Server{
		Key:          k.Private,
		PresharedKey: k.Public.PresharedKey,
		RegionID:     k.Public.RegionID,
		Logf:         logger.Logf(debugf),
		// ControlPort is the only port clients ever dial; everything
		// else is multiplexed over that one connection.
		ServedTCPPorts: []filtertype.PortRange{{First: ControlPort, Last: ControlPort}},
		OnTCP: func(port uint16) func(net.Conn) {
			if port != ControlPort {
				return nil // RST
			}
			return reg.Serve
		},
	}
	if err := s.Start(); err != nil {
		return fmt.Errorf("starting the tailcat server: %w", err)
	}
	defer s.Close()

	fmt.Fprintf(os.Stderr, "# 🐈 cattail server listening, clients connect with:\n")
	fmt.Fprintf(os.Stderr, "#\n")
	fmt.Fprintf(os.Stderr, "#     cattail connect %s --name=<name> <listen:target>\n", addr)
	fmt.Fprintf(os.Stderr, "#\n")
	fmt.Fprintf(os.Stderr, "# Forwarded ports bind to %s. Anyone with this address may expose ports here.\n", bind)

	<-ctx.Done()
	return nil
}

// loadOrCreateKey returns the server's saved identity, creating it on first
// run. The DERP region is picked once, at creation, and stored alongside the
// key, so the printed address is byte-identical on every later startup.
func loadOrCreateKey(ctx context.Context, path string, logf Logf) (*tailcat.PrivateKey, tailcat.Addr, error) {
	b, err := os.ReadFile(path)
	if err == nil {
		var k tailcat.PrivateKey
		if err := json.Unmarshal(b, &k); err != nil {
			return nil, "", fmt.Errorf("parsing %s: %w", path, err)
		}
		if k.Public.RegionID <= 0 {
			return nil, "", fmt.Errorf("%s has no pinned DERP region; delete it to generate a new identity", path)
		}
		return &k, k.Public.Addr(), nil
	}
	if !os.IsNotExist(err) {
		return nil, "", fmt.Errorf("reading %s: %w", path, err)
	}

	logf("no key at %s; generating one", path)
	k := tailcat.NewPrivateKey()

	pick, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	dm, err := tailcat.FetchDERPMap(pick, tailcat.ExpandForServer)
	if err != nil {
		return nil, "", fmt.Errorf("fetching the DERP map: %w", err)
	}
	id, err := tailcat.PickBestRegion(pick, dm)
	if err != nil {
		return nil, "", fmt.Errorf("picking a DERP region: %w", err)
	}
	if id == 0 {
		return nil, "", fmt.Errorf("could not determine the closest DERP region")
	}
	k.Public.RegionID = id

	j, err := json.MarshalIndent(k, "", "\t")
	if err != nil {
		return nil, "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, "", err
	}
	if err := os.WriteFile(path, j, 0600); err != nil {
		return nil, "", fmt.Errorf("writing %s: %w", path, err)
	}
	fmt.Fprintf(os.Stderr, "# Wrote a new server identity to %s (DERP region %d)\n", path, id)
	return k, k.Public.Addr(), nil
}

// DefaultKeyPath is where the server identity lives unless --key says
// otherwise.
func DefaultKeyPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "cattail-server.json"
	}
	return filepath.Join(dir, "cattail", "server.json")
}
