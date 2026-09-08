package main

import (
	"testing"

	"cattail/internal/cattail"
)

func TestParsePortMap(t *testing.T) {
	tests := []struct {
		spec    string
		want    cattail.PortMap
		wantErr bool
	}{
		{"8080:3000", cattail.PortMap{Listen: 8080, Target: 3000}, false},
		{"8080", cattail.PortMap{Listen: 8080, Target: 8080}, false},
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
