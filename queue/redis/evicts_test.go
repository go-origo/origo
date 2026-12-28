package redis

import "testing"

func TestEvicts(t *testing.T) {
	for info, want := range map[string]bool{
		"maxmemory:100\r\nmaxmemory_policy:allkeys-lru\r\n":  true,
		"maxmemory:0\r\nmaxmemory_policy:allkeys-lru\r\n":    false,
		"maxmemory:100\r\nmaxmemory_policy:noeviction\r\n":   false,
		"maxmemory:100\r\nmaxmemory_policy:volatile-lfu\r\n": false,
	} {
		if got := evicts(info); got != want {
			t.Errorf("evicts(%q) = %v", info, got)
		}
	}
}
