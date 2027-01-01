package db

import (
	"testing"
	"time"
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
