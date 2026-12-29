package drivers_test

import (
	"slices"
	"testing"

	"github.com/go-origo/origo/internal/drivers"
)

type config struct{ Drivers []string }

type other struct{ Drivers []string }

func TestRegister(t *testing.T) {
	list := func(c *config) *[]string { return &c.Drivers }
	if got := drivers.Register("a", list); got != "a" {
		t.Errorf("Register returned %q", got)
	}
	drivers.Register("b", list)

	// Two apps never share the array of a list.
	base := config{Drivers: append(make([]string, 0, 8), "built")}
	one, two := base, base
	drivers.Fill(&one)
	one.Drivers[1] = "changed"
	drivers.Fill(&two)
	if !slices.Equal(two.Drivers, []string{"built", "a", "b"}) {
		t.Errorf("drivers = %v", two.Drivers)
	}
	var o other
	drivers.Fill(&o)
	if len(o.Drivers) != 0 {
		t.Errorf("another module got %v", o.Drivers)
	}
}

func TestImport(t *testing.T) {
	if got, want := drivers.Import("session", "redis", "redis"), `import it in bootstrap: _ "github.com/go-origo/origo/session/redis"`; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if got, want := drivers.Import("session", "s3cret", "redis"), "import the package of its driver in bootstrap"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
