package go127repro

import (
	"errors"
	"fmt"
	"reflect"
	"testing"
)

// Result mirrors core.Result[L]: an interface embedding error parameterized by
// a phantom type argument L so function signatures declare error sets.
type Result[L any] interface{ error }

type list1[A any] struct{}

type Err[A any] = Result[list1[A]]

type valueFailure struct {
	Key string
}

func (e valueFailure) Error() string { return "value: " + e.Key }

type ptrFailure struct {
	Key string
}

func (e *ptrFailure) Error() string { return "ptr: " + e.Key }

// directReturn forwards a multi-value call returning (O, Result[L]) straight
// from a generic wrapper returning (O, error). On Go 1.27.4, N:1 conversion in
// cmd/compile/internal/noder/reader.go omits the OCONVIFACE itab rewrite and
// returns the Result[L] itab inside the error interface value.
func directReturn[I, O, L any](f func(I) (O, Result[L]), in I) (O, error) {
	return f(in)
}

// namedAssignReturn exhibits the same N:1 conversion bug because err already has
// type error before the multi-value assignment runs.
func namedAssignReturn[I, O, L any](f func(I) (O, Result[L]), in I) (out O, err error) {
	out, err = f(in)
	return
}

// localAssignReturn preserves interface identity because short declaration binds
// failed with type Result[L] first, so returning (out, failed) uses N:N
// conversion and inserts runtime.typeAssert to build error's itab.
func localAssignReturn[I, O, L any](f func(I) (O, Result[L]), in I) (O, error) {
	out, failed := f(in)
	return out, failed
}

// directSingleReturn is a control case: single-value return f(in) uses the N:N
// path and emits runtime.typeAssert.
func directSingleReturn[I, L any](m func(I) Result[L], in I) error {
	return m(in)
}

func localAssignSingleReturn[I, L any](m func(I) Result[L], in I) error {
	failed := m(in)
	return failed
}

// directNonGenericReturn is a control case: without shape types, N:1 conversion
// emits runtime.typeAssert for Err[valueFailure] -> error.
func directNonGenericReturn(f func(struct{}) (int, Err[valueFailure]), in struct{}) (int, error) {
	return f(in)
}

type identityCase struct {
	name string
	err  error
}

func testCases() (valueFailure, *ptrFailure, error, error, []identityCase) {
	val := valueFailure{Key: "value"}
	ptr := &ptrFailure{Key: "pointer"}
	wrapped := fmt.Errorf("wrap: %w", &ptrFailure{Key: "wrapped"})
	sentinel := errors.New("untyped")
	cases := []identityCase{
		{"nil", nil},
		{"value", val},
		{"pointer", ptr},
		{"wrapped", wrapped},
		{"sentinel", sentinel},
	}
	return val, ptr, wrapped, sentinel, cases
}

// TestWorkaroundPreservesIdentity verifies that assigning the generic Result[L]
// return to a local variable before returning as error preserves ==, errors.Is,
// direct type assertions, and errors.AsType across all failure kinds.
func TestWorkaroundPreservesIdentity(t *testing.T) {
	val, ptr, wrapped, sentinel, cases := testCases()

	for _, tc := range cases {
		t.Run("multi/"+tc.name, func(t *testing.T) {
			_, got := localAssignReturn(func(struct{}) (int, Err[valueFailure]) {
				return 1, tc.err
			}, struct{}{})
			assertPreservedIdentity(t, got, tc.err, val, ptr, wrapped, sentinel)
		})
		t.Run("single/"+tc.name, func(t *testing.T) {
			got := localAssignSingleReturn(func(struct{}) Err[valueFailure] {
				return tc.err
			}, struct{}{})
			assertPreservedIdentity(t, got, tc.err, val, ptr, wrapped, sentinel)
		})
	}
}

func assertPreservedIdentity(t *testing.T, got, want error, val valueFailure, ptr *ptrFailure, wrapped, sentinel error) {
	t.Helper()
	if got != want {
		t.Fatalf("got == want is false: got %T(%v), want %T(%v)", got, got, want, want)
	}
	if !errors.Is(got, want) {
		t.Fatalf("errors.Is(%T, %T) is false", got, want)
	}
	switch want {
	case nil:
		if got != nil {
			t.Fatalf("expected nil error, got %#v", got)
		}
	case val:
		if _, ok := got.(valueFailure); !ok {
			t.Fatalf("direct value assertion got.(valueFailure) failed for %T", got)
		}
		if decoded, ok := errors.AsType[valueFailure](got); !ok || decoded != val {
			t.Fatalf("errors.AsType[valueFailure] failed: decoded=%#v ok=%v", decoded, ok)
		}
	case ptr:
		if _, ok := got.(*ptrFailure); !ok {
			t.Fatalf("direct pointer assertion got.(*ptrFailure) failed for %T", got)
		}
		if decoded, ok := errors.AsType[*ptrFailure](got); !ok || decoded != ptr {
			t.Fatalf("errors.AsType[*ptrFailure] failed: decoded=%#v ok=%v", decoded, ok)
		}
	case wrapped:
		if decoded, ok := errors.AsType[*ptrFailure](got); !ok || decoded.Key != "wrapped" {
			t.Fatalf("errors.AsType[*ptrFailure] on wrapped error failed: decoded=%#v ok=%v", decoded, ok)
		}
	case sentinel:
		if got != sentinel {
			t.Fatalf("sentinel identity lost: got %#v", got)
		}
	}
}

// TestDirectReturnIdentityMismatch records and asserts the observed Go 1.27.4
// compiler behavior where direct N:1 return forwarding breaks non-nil interface
// equality, errors.Is, concrete type assertions, and errors.AsType on the outer
// error value, while reflection (reflect.TypeOf and errors.As) still observes
// the dynamic concrete type.
func TestDirectReturnIdentityMismatch(t *testing.T) {
	val, ptr, wrapped, sentinel, cases := testCases()

	for _, tc := range cases {
		t.Run("direct/"+tc.name, func(t *testing.T) {
			_, got := directReturn(func(struct{}) (int, Err[valueFailure]) {
				return 1, tc.err
			}, struct{}{})
			assertGo127Mismatch(t, "directReturn", got, tc.err, val, ptr, wrapped)
		})
		t.Run("named_assign/"+tc.name, func(t *testing.T) {
			_, got := namedAssignReturn(func(struct{}) (int, Err[valueFailure]) {
				return 1, tc.err
			}, struct{}{})
			assertGo127Mismatch(t, "namedAssignReturn", got, tc.err, val, ptr, wrapped)
		})
		t.Run("control_single/"+tc.name, func(t *testing.T) {
			got := directSingleReturn(func(struct{}) Err[valueFailure] {
				return tc.err
			}, struct{}{})
			assertPreservedIdentity(t, got, tc.err, val, ptr, wrapped, sentinel)
		})
		t.Run("control_nongeneric/"+tc.name, func(t *testing.T) {
			_, got := directNonGenericReturn(func(struct{}) (int, Err[valueFailure]) {
				return 1, tc.err
			}, struct{}{})
			assertPreservedIdentity(t, got, tc.err, val, ptr, wrapped, sentinel)
		})
	}
}

func assertGo127Mismatch(t *testing.T, label string, got, want error, val valueFailure, ptr *ptrFailure, wrapped error) {
	t.Helper()
	eq := got == want
	is := errors.Is(got, want)
	_, assertVal := got.(valueFailure)
	_, asTypeVal := errors.AsType[valueFailure](got)
	_, assertPtr := got.(*ptrFailure)
	_, asTypePtr := errors.AsType[*ptrFailure](got)
	sameReflectType := reflect.TypeOf(got) == reflect.TypeOf(want)

	t.Logf("%-18s got=%T want=%T sameReflectType=%v eq=%v errors.Is=%v assertVal=%v asTypeVal=%v assertPtr=%v asTypePtr=%v",
		label, got, want, sameReflectType, eq, is, assertVal, asTypeVal, assertPtr, asTypePtr)

	if want == nil {
		if !eq || !is || !sameReflectType {
			t.Fatalf("%s(nil): unexpected mismatch eq=%v is=%v sameReflectType=%v", label, eq, is, sameReflectType)
		}
		return
	}

	if !sameReflectType {
		t.Fatalf("%s: expected reflect.TypeOf(got)==reflect.TypeOf(want), got %v vs %v", label, reflect.TypeOf(got), reflect.TypeOf(want))
	}
	if eq || is {
		t.Fatalf("%s: expected Go 1.27.4 itab mismatch (got == want -> %v, errors.Is -> %v)", label, eq, is)
	}

	switch want {
	case val:
		if assertVal || asTypeVal {
			t.Fatalf("%s(value): expected concrete assertion/AsType failure on Go 1.27.4, got assertVal=%v asTypeVal=%v", label, assertVal, asTypeVal)
		}
		var target valueFailure
		if !errors.As(got, &target) || target != val {
			t.Fatalf("%s(value): expected reflect-based errors.As to succeed, got target=%#v", label, target)
		}
	case ptr:
		if assertPtr || asTypePtr {
			t.Fatalf("%s(pointer): expected concrete assertion/AsType failure on Go 1.27.4, got assertPtr=%v asTypePtr=%v", label, assertPtr, asTypePtr)
		}
		var target *ptrFailure
		if !errors.As(got, &target) || target != ptr {
			t.Fatalf("%s(pointer): expected reflect-based errors.As to succeed, got target=%#v", label, target)
		}
	case wrapped:
		// errors.AsType[*ptrFailure] succeeds only after Unwrap() returns a
		// freshly boxed error interface for the inner *ptrFailure.
		if !asTypePtr {
			t.Fatalf("%s(wrapped): expected errors.AsType[*ptrFailure] via Unwrap() to succeed", label)
		}
	}
}
