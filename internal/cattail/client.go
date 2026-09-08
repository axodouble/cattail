package cattail

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/tailscale/tailcat"
	"tailscale.com/types/key"
	"tailscale.com/types/logger"
)

const (
	minBackoff = 1 * time.Second
	maxBackoff = 30 * time.Second

	// stableSession is how long a session must last before a later
	// disconnect counts as a fresh outage and resets the backoff.
	stableSession = 60 * time.Second

	// dialTimeout bounds a single connection attempt. Without it a dial
	// into a server that has restarted underneath us can retry inside the
	// tunnel indefinitely, and the reconnect loop never gets its turn.
	dialTimeout = 30 * time.Second
)

// RunClient dials the server and keeps the tunnel up until ctx is cancelled.
// It returns without error on cancellation, and with one if the server
// refused the registration or, with retry off, the session dropped.
func RunClient(ctx context.Context, addr string, reg Register, retry bool, logf Logf) error {
	backoff := minBackoff
	for {
		start := time.Now()
		err := connectOnce(ctx, addr, reg, logf)
		if ctx.Err() != nil {
			return nil
		}
		if time.Since(start) > stableSession {
			// The session held up, so this is a fresh outage rather
			// than a server that keeps dropping us.
			backoff = minBackoff
		}

		// A refusal is about the registration itself, so retrying it
		// would just be refused again.
		var rejected *RejectedError
		if errors.As(err, &rejected) {
			return err
		}
		if !retry {
			return err
		}

		logf("%v; reconnecting in %v", err, backoff)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

// connectOnce builds a tailcat client, runs one session, and tears the client
// down again. It always returns a non-nil error describing how the session
// ended.
//
// The client is deliberately not reused across attempts. Its tunnel state is
// tied to one server process, so after the server restarts an old client can
// no longer reach it, however long it retries; a new one connects at once.
func connectOnce(ctx context.Context, addr string, reg Register, logf Logf) error {
	cl := &tailcat.Client{
		Server: tailcat.Addr(addr),
		Key:    key.NewNode(), // ephemeral; the server has no allowlist
		Logf:   logger.Logf(debugf),
	}
	defer cl.Close()

	dialCtx, cancel := context.WithTimeout(ctx, dialTimeout)
	conn, err := cl.DialTCPPort(dialCtx, ControlPort)
	// The context bounds the dial only; the returned conn outlives it.
	cancel()
	if err != nil {
		return fmt.Errorf("connecting to the server: %w", err)
	}
	defer conn.Close()

	logf("connected as %q", reg.Name)
	return RunAgent(ctx, conn, reg, dialTarget, logf)
}
