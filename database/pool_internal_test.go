package db

import (
	"testing"
	"time"

	"github.com/go-origo/origo"
)

func TestNamedPoolInheritance(t *testing.T) {
	c := Config{
		MaxConnections:     10,
		MaxIdleConnections: 10,
		MaxLifetime:        30 * time.Minute,
		MaxIdleTime:        5 * time.Minute,
		ConnectionPools:    map[string]PoolConfig{"stats": {MaxConnections: new(3)}},
	}
	got := effectivePool(c, "stats")
	if got.MaxConnections != 3 || got.MaxIdleConnections != 3 || got.MaxLifetime != c.MaxLifetime || got.MaxIdleTime != c.MaxIdleTime {
		t.Errorf("inherited pool = %+v, want 3/3/30m/5m", got)
	}
}

// A pool that got the shared limit, or its address, before it was resolved
// inherits it, and the map of the app stays as it is.
func TestNamedPoolCopiesUnresolvedLimit(t *testing.T) {
	c := Config{MaxConnections: 4, MaxIdleConnections: inheritIdle}
	pools := map[string]PoolConfig{
		"copy":    {MaxConnections: new(3), MaxIdleConnections: new(c.MaxIdleConnections)},
		"address": {MaxConnections: new(3), MaxIdleConnections: &c.MaxIdleConnections},
		"own":     {MaxConnections: new(3), MaxIdleConnections: new(1)},
	}
	c.ConnectionPools = pools
	defaults(&c, origo.AppConfig{})
	for name, want := range map[string]int{"copy": 3, "address": 3, "own": 1} {
		if got := effectivePool(c, name).MaxIdleConnections; got != want {
			t.Errorf("%s: MaxIdleConnections = %d, want %d", name, got, want)
		}
	}
	if pools["copy"].MaxIdleConnections == nil {
		t.Error("Defaults changed the map of the app")
	}
}
