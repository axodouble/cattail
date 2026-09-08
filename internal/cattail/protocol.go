package cattail

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
)

// ControlPort is the TCP port on the cattail server that clients dial. It is
// the only port the server accepts, and every proxied connection is
// multiplexed back over that one connection.
const ControlPort = 4242

// maxFrame bounds a control frame so a peer cannot make us allocate freely.
const maxFrame = 64 << 10

// PortMap is one exposed port. The server listens on Listen and proxies each
// connection to Target, dialled from the client's side of the tunnel. Host
// names the machine the client dials: empty means its own loopback, which is
// the common case, and anything else is some other host the client can reach.
type PortMap struct {
	Listen uint16 `json:"listen"`
	Host   string `json:"host,omitempty"`
	Target uint16 `json:"target"`
}

// Dest is the address the client dials for this mapping, resolved on the
// client's own network. Only the client ever uses it; the server just logs it.
func (p PortMap) Dest() string {
	host := p.Host
	if host == "" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, strconv.Itoa(int(p.Target)))
}

// String renders the mapping the way it would be typed on the command line.
func (p PortMap) String() string {
	if p.Host == "" {
		return fmt.Sprintf("%d:%d", p.Listen, p.Target)
	}
	return fmt.Sprintf("%d:%s", p.Listen, p.Dest())
}

// Register is the first frame a client sends after connecting.
type Register struct {
	Name  string    `json:"name"`
	Ports []PortMap `json:"ports"`
}

// Validate reports whether the registration is self-consistent. The server
// checks this before looking at any other client's claims.
func (r *Register) Validate() error {
	if r.Name == "" {
		return fmt.Errorf("empty client name")
	}
	if len(r.Name) > 64 {
		return fmt.Errorf("client name is longer than 64 bytes")
	}
	if len(r.Ports) == 0 {
		return fmt.Errorf("no ports offered")
	}
	seen := make(map[uint16]bool, len(r.Ports))
	for _, p := range r.Ports {
		if p.Listen == 0 {
			return fmt.Errorf("listen port may not be 0")
		}
		if p.Target == 0 {
			return fmt.Errorf("target port may not be 0")
		}
		if err := validateHost(p.Host); err != nil {
			return err
		}
		if seen[p.Listen] {
			return fmt.Errorf("listen port %d is offered twice", p.Listen)
		}
		seen[p.Listen] = true
	}
	return nil
}

// validateHost checks that a target host is an IP address or a plausible DNS
// name. The client is the only side that ever dials it, so this is not a
// security boundary; it keeps a malformed offer from being accepted and then
// puzzled over in the log.
func validateHost(h string) error {
	if h == "" {
		return nil // the client's own loopback
	}
	if len(h) > 255 {
		return fmt.Errorf("target host is longer than 255 bytes")
	}
	if net.ParseIP(h) != nil {
		return nil
	}
	bad := fmt.Errorf("target host %q is neither an IP address nor a host name", h)
	for _, label := range strings.Split(strings.TrimSuffix(h, "."), ".") {
		if label == "" || len(label) > 63 {
			return bad
		}
		for _, c := range label {
			switch {
			case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_':
			default:
				return bad
			}
		}
	}
	return nil
}

// RegisterReply is the server's answer to a Register frame.
type RegisterReply struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// writeFrame writes v as a length-prefixed JSON frame. The length prefix
// keeps the reader from consuming bytes past the frame, so the same
// connection can be handed to yamux immediately afterwards.
func writeFrame(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(b) > maxFrame {
		return fmt.Errorf("frame of %d bytes exceeds the %d byte limit", len(b), maxFrame)
	}
	buf := make([]byte, 2+len(b))
	binary.BigEndian.PutUint16(buf, uint16(len(b)))
	copy(buf[2:], b)
	_, err = w.Write(buf)
	return err
}

// readFrame reads one frame written by writeFrame into v, consuming exactly
// the bytes of that frame and no more.
func readFrame(r io.Reader, v any) error {
	var hdr [2]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return err
	}
	n := binary.BigEndian.Uint16(hdr[:])
	if n == 0 {
		return fmt.Errorf("empty frame")
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// writePort writes the stream header: the listen port the connection arrived
// on. The client maps that back to one of its own targets, so the server
// never names a port on the client's machine.
func writePort(w io.Writer, port uint16) error {
	var b [2]byte
	binary.BigEndian.PutUint16(b[:], port)
	_, err := w.Write(b[:])
	return err
}

// readPort reads the header written by writePort.
func readPort(r io.Reader) (uint16, error) {
	var b [2]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint16(b[:]), nil
}
