package mcp

import (
	"runtime/debug"
	"testing"
)

func TestBuildVersion(t *testing.T) {
	tests := []struct {
		name string
		info *debug.BuildInfo
		ok   bool
		want string
	}{
		{"unavailable", nil, false, "0.0.0"},
		{"nil info", nil, true, "0.0.0"},
		{"empty", &debug.BuildInfo{}, true, "0.0.0"},
		{"devel", &debug.BuildInfo{Main: debug.Module{Version: "(devel)"}}, true, "0.0.0"},
		{"tagged", &debug.BuildInfo{Main: debug.Module{Version: "v1.2.3"}}, true, "v1.2.3"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := buildVersion(tt.info, tt.ok); got != tt.want {
				t.Fatalf("buildVersion = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestDefaultVersionFromBuildInfo(t *testing.T) {
	want := buildVersion(debug.ReadBuildInfo())
	if got := New(Config{}).cfg.Version; got != want {
		t.Fatalf("default Version = %q, want %q", got, want)
	}
	if got := New(Config{Version: "9.9"}).cfg.Version; got != "9.9" {
		t.Fatalf("explicit Version = %q", got)
	}
}
