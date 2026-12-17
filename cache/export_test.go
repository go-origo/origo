package cache

import "time"

// NewMemory lets the external tests run the store contract on the memory driver.
func NewMemory(now func() time.Time) Store { return newMemory(clockOf(now), DefaultMaxEntries) }
