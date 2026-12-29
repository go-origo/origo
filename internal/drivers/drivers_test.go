package drivers_test

import (
	"slices"
	"testing"

	"github.com/go-origo/origo/internal/drivers"
)

type driver struct{ Name, From string }

type config struct{ Drivers []driver }

type other struct{ Drivers []driver }

func TestRegister(t *testing.T) {
	list := func(c *config) *[]driver { return &c.Drivers }
	a, b, built := driver{"a", "import"}, driver{"b", "import"}, driver{"built", ""}
	if got := drivers.Register(a, list); got != a {
		t.Errorf("Register returned %q", got)
	}
	drivers.Register(b, list)

	// Two apps never share the array of a list.
	base := config{Drivers: append(make([]driver, 0, 8), built)}
	one, two := base, base
	drivers.Fill(&one)
	one.Drivers[1].Name = "changed"
	drivers.Fill(&two)
	if !slices.Equal(two.Drivers, []driver{built, a, b}) {
		t.Errorf("drivers = %v", two.Drivers)
	}
	var o other
	drivers.Fill(&o)
	if len(o.Drivers) != 0 {
		t.Errorf("another module got %v", o.Drivers)
	}

	// The app appends one it imports, or replaces it, or lists its own twice.
	own := driver{"a", "app"}
	given := append(two.Drivers, a, own, built)
	two.Drivers = given
	drivers.Settle(&two)
	if !slices.Equal(two.Drivers, []driver{built, b, own, built}) {
		t.Errorf("settled drivers = %v", two.Drivers)
	}
	if !slices.Equal(given, []driver{built, a, b, a, own, built}) {
		t.Errorf("Settle changed the list of the app: %v", given)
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
