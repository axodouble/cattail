package cattail

import (
	"bytes"
	"encoding/binary"
	"io"
	"strings"
	"testing"
)

func TestFrameRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	want := Register{Name: "laptop", Ports: []PortMap{{Listen: 8080, Target: 3000}}}
	if err := writeFrame(&buf, want); err != nil {
		t.Fatalf("writeFrame: %v", err)
	}
	var got Register
	if err := readFrame(&buf, &got); err != nil {
		t.Fatalf("readFrame: %v", err)
	}
	if got.Name != want.Name || len(got.Ports) != 1 || got.Ports[0] != want.Ports[0] {
		t.Errorf("round trip gave %+v, want %+v", got, want)
	}
}

// readFrame must not consume a byte past its own frame: the same connection
// is handed to yamux immediately afterwards.
func TestReadFrameLeavesTrailingBytes(t *testing.T) {
	var buf bytes.Buffer
	if err := writeFrame(&buf, Register{Name: "a"}); err != nil {
		t.Fatal(err)
	}
	buf.WriteString("yamux would start here")

	var got Register
	if err := readFrame(&buf, &got); err != nil {
		t.Fatalf("readFrame: %v", err)
	}
	if rest := buf.String(); rest != "yamux would start here" {
		t.Errorf("trailing bytes are %q, want them untouched", rest)
	}
}

func TestReadFrameErrors(t *testing.T) {
	tests := []struct {
		name string
		in   []byte
		want error // nil means "any error"
	}{
		{"empty", nil, io.EOF},
		{"truncated header", []byte{0x00}, nil},
		{"zero length", []byte{0x00, 0x00}, nil},
		{"truncated body", []byte{0x00, 0x10, 'a'}, nil},
		{"not json", append([]byte{0x00, 0x03}, "abc"...), nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var v Register
			err := readFrame(bytes.NewReader(tt.in), &v)
			if err == nil {
				t.Fatal("got nil error, want one")
			}
			if tt.want != nil && err != tt.want {
				t.Errorf("got %v, want %v", err, tt.want)
			}
		})
	}
}

func TestWriteFrameRejectsOversize(t *testing.T) {
	big := Register{Name: strings.Repeat("x", maxFrame+1)}
	if err := writeFrame(io.Discard, big); err == nil {
		t.Fatal("got nil error for an oversize frame, want one")
	}
}

func TestPortHeaderRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	for _, want := range []uint16{1, 8080, 65535} {
		buf.Reset()
		if err := writePort(&buf, want); err != nil {
			t.Fatalf("writePort(%d): %v", want, err)
		}
		if n := buf.Len(); n != 2 {
			t.Errorf("writePort(%d) wrote %d bytes, want 2", want, n)
		}
		got, err := readPort(&buf)
		if err != nil {
			t.Fatalf("readPort: %v", err)
		}
		if got != want {
			t.Errorf("got port %d, want %d", got, want)
		}
	}
}

func TestReadPortTruncated(t *testing.T) {
	if _, err := readPort(bytes.NewReader([]byte{0x1f})); err == nil {
		t.Fatal("got nil error for a truncated header, want one")
	}
}

func TestPortHeaderIsBigEndian(t *testing.T) {
	var buf bytes.Buffer
	if err := writePort(&buf, 8080); err != nil {
		t.Fatal(err)
	}
	if got := binary.BigEndian.Uint16(buf.Bytes()); got != 8080 {
		t.Errorf("header decodes as %d big-endian, want 8080", got)
	}
}

func TestPortMapDestAndString(t *testing.T) {
	tests := []struct {
		p        PortMap
		wantDest string
		wantStr  string
	}{
		{PortMap{Listen: 8080, Target: 3000}, "127.0.0.1:3000", "8080:3000"},
		{PortMap{Listen: 8080, Host: "192.168.1.5", Target: 3000}, "192.168.1.5:3000", "8080:192.168.1.5:3000"},
		{PortMap{Listen: 8080, Host: "nas.lan", Target: 80}, "nas.lan:80", "8080:nas.lan:80"},
		{PortMap{Listen: 8080, Host: "::1", Target: 3000}, "[::1]:3000", "8080:[::1]:3000"},
	}
	for _, tt := range tests {
		t.Run(tt.wantStr, func(t *testing.T) {
			if got := tt.p.Dest(); got != tt.wantDest {
				t.Errorf("Dest() = %q, want %q", got, tt.wantDest)
			}
			if got := tt.p.String(); got != tt.wantStr {
				t.Errorf("String() = %q, want %q", got, tt.wantStr)
			}
		})
	}
}

func TestRegisterValidate(t *testing.T) {
	tests := []struct {
		name    string
		reg     Register
		wantErr bool
	}{
		{"ok", Register{Name: "a", Ports: []PortMap{{Listen: 1, Target: 2}}}, false},
		{"no name", Register{Ports: []PortMap{{Listen: 1, Target: 2}}}, true},
		{"long name", Register{Name: strings.Repeat("x", 65), Ports: []PortMap{{Listen: 1, Target: 2}}}, true},
		{"no ports", Register{Name: "a"}, true},
		{"zero listen", Register{Name: "a", Ports: []PortMap{{Listen: 0, Target: 2}}}, true},
		{"zero target", Register{Name: "a", Ports: []PortMap{{Listen: 1, Target: 0}}}, true},
		{"duplicate listen", Register{Name: "a", Ports: []PortMap{{Listen: 1, Target: 2}, {Listen: 1, Target: 3}}}, true},
		{"duplicate target is fine", Register{Name: "a", Ports: []PortMap{{Listen: 1, Target: 9}, {Listen: 2, Target: 9}}}, false},
		{"ipv4 host", Register{Name: "a", Ports: []PortMap{{Listen: 1, Host: "192.168.1.5", Target: 2}}}, false},
		{"ipv6 host", Register{Name: "a", Ports: []PortMap{{Listen: 1, Host: "fd00::1", Target: 2}}}, false},
		{"dns host", Register{Name: "a", Ports: []PortMap{{Listen: 1, Host: "nas.lan.", Target: 2}}}, false},
		{"same host twice is fine", Register{Name: "a", Ports: []PortMap{{Listen: 1, Host: "nas", Target: 2}, {Listen: 2, Host: "nas", Target: 3}}}, false},
		{"host with a slash", Register{Name: "a", Ports: []PortMap{{Listen: 1, Host: "nas/../etc", Target: 2}}}, true},
		{"host with a space", Register{Name: "a", Ports: []PortMap{{Listen: 1, Host: "nas lan", Target: 2}}}, true},
		{"host with a port in it", Register{Name: "a", Ports: []PortMap{{Listen: 1, Host: "nas:80", Target: 2}}}, true},
		{"empty host label", Register{Name: "a", Ports: []PortMap{{Listen: 1, Host: "nas..lan", Target: 2}}}, true},
		{"long host", Register{Name: "a", Ports: []PortMap{{Listen: 1, Host: strings.Repeat("x", 256), Target: 2}}}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.reg.Validate()
			if (err != nil) != tt.wantErr {
				t.Errorf("Validate() = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}
