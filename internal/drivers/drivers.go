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

// added is a registered driver, in terms of the configuration of its module.
type added struct{ fill, settle func(cfg any) }

var (
	mu  sync.Mutex
	all = map[reflect.Type][]added{}
)

// Register adds d, a struct with a Name, to the list that field returns, in each C an app
// starts from, and returns d. Call it while packages are initialized.
func Register[C, D any](d D, field func(*C) *[]D) D {
	name := nameOf(d)
	mu.Lock()
	defer mu.Unlock()
	t := reflect.TypeFor[C]()
	all[t] = append(all[t], added{
		fill: func(cfg any) {
			list := field(cfg.(*C))
			*list = append(slices.Clip(*list), d)
		},
		settle: func(cfg any) {
			list := field(cfg.(*C))
			var same int
			for _, o := range *list {
				if nameOf(o) == name {
					same++
				}
			}
			if same < 2 {
				return
			}
			*list = slices.DeleteFunc(slices.Clone(*list), func(o D) bool {
				if nameOf(o) != name {
					return false
				}
				same--
				return same > 0
			})
		},
	})
	return d
}

func nameOf[D any](d D) string { return reflect.ValueOf(d).FieldByName("Name").String() }

// Fill adds the registered drivers to cfg.
func Fill[C any](cfg *C) {
	for _, a := range of[C]() {
		a.fill(cfg)
	}
}

// Settle keeps, of the drivers in cfg with the name of a registered one, only the last: an app
// that appends a driver it also imports has it once, and may replace one with its own.
func Settle[C any](cfg *C) {
	for _, a := range of[C]() {
		a.settle(cfg)
	}
}

func of[C any]() []added {
	mu.Lock()
	defer mu.Unlock()
	return all[reflect.TypeFor[C]()]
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
