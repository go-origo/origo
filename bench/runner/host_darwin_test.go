package main

import "testing"

func TestParsePsTime(t *testing.T) {
	for raw, want := range map[string]uint64{
		"0:00.00": 0, "0:01.25": 125, "12:03.40": 72340, "1:02:03.04": 372304, "1-00:00:00.01": 8640001,
	} {
		if got, err := parsePsTime(raw); err != nil || got != want {
			t.Errorf("parsePsTime(%q) = %d, %v, want %d", raw, got, err, want)
		}
	}
	if _, err := parsePsTime("x:00.00"); err == nil {
		t.Error("parsePsTime(malformed) succeeded")
	}
}
