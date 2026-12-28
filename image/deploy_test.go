package image

import "testing"

func TestDeploy(t *testing.T) {
	for _, tc := range []struct {
		cfg  Config
		warn bool
	}{
		{Config{Driver: Go}, false},
		{Config{Driver: Go, MaxPixels: 30_000_000, Concurrency: 1}, false},
		{Config{Driver: Go, MaxPixels: 50_000_000}, true},
		{Config{Driver: Go, Concurrency: 8}, true},
		{Config{Driver: "vips", MaxPixels: 50_000_000, Concurrency: 8}, false},
	} {
		if got := deploy(tc.cfg); (len(got) > 0) != tc.warn {
			t.Errorf("deploy(%+v) = %q, want a warning: %v", tc.cfg, got, tc.warn)
		}
	}
}
