package main

import (
	"flag"
	"io"
	"slices"
	"testing"

	"git.jas.pe/labs/cattail/internal/cattail"
)

func TestParsePortMap(t *testing.T) {
	tests := []struct {
		spec    string
		want    cattail.PortMap
		wantErr bool
	}{
		{"8080:3000", cattail.PortMap{Listen: 8080, Target: 3000}, false},
		{"8080", cattail.PortMap{Listen: 8080, Target: 8080}, false},
		{"8080:192.168.1.5:3000", cattail.PortMap{Listen: 8080, Host: "192.168.1.5", Target: 3000}, false},
		{"8080:nas.lan:80", cattail.PortMap{Listen: 8080, Host: "nas.lan", Target: 80}, false},
		{"8080:[fd00::1]:3000", cattail.PortMap{Listen: 8080, Host: "fd00::1", Target: 3000}, false},
		{"8080:fd00::1:3000", cattail.PortMap{}, true}, // unbracketed IPv6 is ambiguous
		{"8080::3000", cattail.PortMap{}, true},
		{"8080:nas.lan:", cattail.PortMap{}, true},
		{"8080:nas.lan:abc", cattail.PortMap{}, true},
		{"8080:nas.lan:0", cattail.PortMap{}, true},
		{"0:3000", cattail.PortMap{}, true},
		{"8080:0", cattail.PortMap{}, true},
		{"70000:3000", cattail.PortMap{}, true},
		{"", cattail.PortMap{}, true},
		{"abc:3000", cattail.PortMap{}, true},
		{"8080:abc", cattail.PortMap{}, true},
	}
	for _, tt := range tests {
		t.Run(tt.spec, func(t *testing.T) {
			got, err := parsePortMap(tt.spec)
			if (err != nil) != tt.wantErr {
				t.Fatalf("parsePortMap(%q) error = %v, wantErr %v", tt.spec, err, tt.wantErr)
			}
			if err == nil && got != tt.want {
				t.Errorf("parsePortMap(%q) = %+v, want %+v", tt.spec, got, tt.want)
			}
		})
	}
}

// Flags must work before, after, and between the positional arguments: the
// address is what people naturally type first, and it is what the server's
// own hint tells them to type first.
func TestParseFlagsAcceptsFlagsAnywhere(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		wantName string
		wantPos  []string
	}{
		{"flags first", []string{"--name=web", "tcADDR", "8080:80"}, "web", []string{"tcADDR", "8080:80"}},
		{"flags after the address", []string{"tcADDR", "--name=web", "8080:80"}, "web", []string{"tcADDR", "8080:80"}},
		{"flags last", []string{"tcADDR", "8080:80", "--name=web"}, "web", []string{"tcADDR", "8080:80"}},
		{"no flags", []string{"tcADDR", "8080:80"}, "dflt", []string{"tcADDR", "8080:80"}},
		{"several mappings", []string{"tcADDR", "--name=web", "80:80", "443:443"}, "web", []string{"tcADDR", "80:80", "443:443"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fs := flag.NewFlagSet("connect", flag.ContinueOnError)
			fs.SetOutput(io.Discard)
			name := fs.String("name", "dflt", "")
			got, err := parseFlags(fs, tt.args)
			if err != nil {
				t.Fatalf("parseFlags: %v", err)
			}
			if *name != tt.wantName {
				t.Errorf("--name = %q, want %q", *name, tt.wantName)
			}
			if !slices.Equal(got, tt.wantPos) {
				t.Errorf("positional = %q, want %q", got, tt.wantPos)
			}
		})
	}
}
