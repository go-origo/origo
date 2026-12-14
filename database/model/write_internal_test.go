package model

import (
	"reflect"
	"testing"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/database/internal/plan"
)

type cachedPost struct {
	ID    int64
	Title string
}

type namedPatch struct {
	Title core.Sometimes[string] `db:"title"`
}

// B4: anonymous patch types are compiled each time, never cached.
func TestPatchPlanCachesNamedTypesOnly(t *testing.T) {
	d, err := plan.DescribeModel(reflect.TypeFor[cachedPost]())
	if err != nil {
		t.Fatal(err)
	}
	anon := reflect.TypeOf(struct {
		Title core.Sometimes[string] `db:"title"`
	}{})
	count := func() (n int) {
		patchPlans.Range(func(any, any) bool { n++; return true })
		return n
	}
	before := count()
	for _, typ := range []reflect.Type{anon, reflect.TypeFor[namedPatch]()} {
		if _, err := patchPlan(d, typ); err != nil {
			t.Fatal(err)
		}
	}
	if n := count() - before; n != 1 {
		t.Fatalf("cached %d patch plans, want only the named one", n)
	}
}
