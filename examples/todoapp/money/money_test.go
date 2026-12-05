package money

import "testing"

func TestMoneyText(t *testing.T) {
	for _, in := range []string{"0.00", "10.50", "1234.05"} {
		var m Money
		if err := m.UnmarshalText([]byte(in)); err != nil {
			t.Fatalf("UnmarshalText(%q) = %v", in, err)
		}
		if out, _ := m.MarshalText(); string(out) != in {
			t.Errorf("round trip %q = %q", in, out)
		}
	}
	for _, in := range []string{"", "10", "10.5", "10.500", "-1.00", "a.00", "1.0x", "1.-1"} {
		var m Money
		if err := m.UnmarshalText([]byte(in)); err == nil {
			t.Errorf("UnmarshalText(%q) = nil, want an error", in)
		}
	}
}
