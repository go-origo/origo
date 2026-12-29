// Package drivers adds drivers to the configuration of their module when their package is
// imported, so that an app does not list them.
package drivers

import (
	"fmt"
	"reflect"
	"slices"
	"sync"
)

const root = "github.com/go-origo/origo/"

var (
	mu   sync.Mutex
	adds = map[reflect.Type][]func(cfg any){}
)

// Register adds d to the list that field returns, in each C an app starts from, and
// returns d. Call it while packages are initialized.
func Register[C, D any](d D, field func(*C) *[]D) D {
	mu.Lock()
	defer mu.Unlock()
	t := reflect.TypeFor[C]()
	adds[t] = append(adds[t], func(cfg any) {
		list := field(cfg.(*C))
		*list = append(slices.Clip(*list), d)
	})
	return d
}

// Fill adds the registered drivers to cfg.
func Fill[C any](cfg *C) {
	mu.Lock()
	defer mu.Unlock()
	for _, add := range adds[reflect.TypeFor[C]()] {
		add(cfg)
	}
}

// Import ends the error about a driver that is not there: it says what to import. name is the
// driver the app asks for, module the path of its module, relative to origo's, and packages the
// drivers of origo in it, each in a package with its name. A name that is none of them is not
// quoted.
func Import(module, name string, packages ...string) string {
	if slices.Contains(packages, name) {
		return fmt.Sprintf("import it in bootstrap: _ %q", root+module+"/"+name)
	}
	return "import the package of its driver in bootstrap"
}
