package conv

import (
	"errors"
	"testing"
)

type E struct{ s string }

func (e *E) Error() string { return e.s }

type L interface{ Errors() []error }
type Err[T L] interface{ error }
type list struct{}

func (list) Errors() []error { return nil }

type list2 struct{}

func (list2) Errors() []error { return nil }

type Plain interface{ error }

var ptr = &E{"x"}
var sentinel error = ptr

//go:noinline
func db() (int, error) { return 0, sentinel }

// ---- what users write, without generics
func userVar() (int, Err[list])         { return 0, sentinel }
func userPtr() (int, Err[list])         { return 0, ptr }
func userForward() (int, Err[list])     { return db() }
func userOther() (int, Err[list2])      { return userForward() } // one list to another
func userAssign() (int, Err[list])      { n, err := db(); return n, err }
func userNamed() (n int, err Err[list]) { n, err = db(); return }
func userBack() (int, error)            { return userForward() }
func userBackAssign() (int, error)      { n, err := userForward(); return n, err }

// ---- what users could write with generics
func genForward[T any](f func() (T, error)) (T, Err[list])     { return f() }
func genAssign[T any](f func() (T, error)) (T, Err[list])      { v, err := f(); return v, err }
func genVar[T any]() (v T, _ Err[list])                        { return v, sentinel }
func genNamed[T any](f func() (T, error)) (v T, err Err[list]) { v, err = f(); return }

type svc[T any] struct{ f func() (T, error) }

func (s svc[T]) Get() (T, Err[list]) { return s.f() }

// ---- what the framework writes
func fwForward[O any, T L](f func() (O, Err[T])) (O, error)     { return f() }
func fwAssign[O any, T L](f func() (O, Err[T])) (O, error)      { v, err := f(); return v, err }
func fwExplicit[O any, T L](f func() (O, Err[T])) (O, error)    { v, err := f(); return v, error(err) }
func fwNamed[O any, T L](f func() (O, Err[T])) (v O, err error) { v, err = f(); return }
func fwOnlyErr[T L](f func() Err[T]) error                      { return f() }
func fwPlain[O any](f func() (O, Plain)) (O, error)             { return f() }
func plainForward() (int, Plain)                                { return 0, sentinel }

func Test(t *testing.T) {
	check := func(name string, err error) {
		_, as := errors.AsType[*E](err)
		_, a := err.(*E)
		ok := as && a && err == sentinel && errors.Is(err, sentinel)
		t.Logf("%-34s ok=%v (AsType=%v assertion=%v ==%v)", name, ok, as, a, err == sentinel)
	}
	e1 := func(_ int, err Err[list]) error { return err }
	e2 := func(_ int, err Err[list2]) error { return err }
	e3 := func(_ int, err error) error { return err }
	check("user: return var", e1(userVar()))
	check("user: return pointer", e1(userPtr()))
	check("user: return db()", e1(userForward()))
	check("user: return otherList()", e2(userOther()))
	check("user: n, err := db()", e1(userAssign()))
	check("user: named results", e1(userNamed()))
	check("user: back to error", e3(userBack()))
	check("user: back, assigned", e3(userBackAssign()))
	check("generic user: return f()", e1(genForward(db)))
	check("generic user: v, err := f()", e1(genAssign(db)))
	check("generic user: return var", e1(genVar[int]()))
	check("generic user: named", e1(genNamed(db)))
	check("generic user: method", e1(svc[int]{db}.Get()))
	check("framework: return f()", e3(fwForward(userVar)))
	check("framework: v, err := f()", e3(fwAssign(userVar)))
	check("framework: error(err)", e3(fwExplicit(userVar)))
	check("framework: named", e3(fwNamed(userVar)))
	check("framework: only an error", fwOnlyErr(func() Err[list] { return sentinel }))
	check("framework: plain interface{ error }", e3(fwPlain(plainForward)))
}
