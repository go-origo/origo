# Go 1.27 `Result[L]` Interface-Identity Reproducer

Standalone minimal reproducer for the Go 1.27.4 compiler bug documented in [ADR-008](../../ARCHITECTURE_DECISIONS.md#adr-008-go-127-resultl-interface-conversion-workaround).

## Background

`gowuwu` encodes declared command and middleware error sets in return types using a parameterized interface (`core/errors.go`):

```go
type Result[L failures] interface{ error }
type Err[A Failure] = Result[list1[A]]
```

Generic wrappers in `core/command.go` and `core/app.go` convert `(O, Result[L])` back into `(O, error)`. On Go 1.27.4, returning a multi-value call directly (`return f(ctx, in)`) breaks runtime error identity checks unless the results are bound to local variables first (`out, failed := f(ctx, in); return out, failed`).

## Root Cause Observed on `go1.27.4-X:nodwarf5`

When a generic function converts a tuple element between two non-identical, non-empty interfaces that share an identical method set (`Result[L]` and `error`), the compiler takes different code paths depending on the return form:

- **Direct `N:1` return (`return f(in)`) and `N:1` named-result assignment (`out, err = f(in); return`)**: In `cmd/compile/internal/noder/reader.go` (`multiExpr`), the `N:1` tuple conversion creates an `ir.ConvExpr`, calls `typecheck.Expr`, and leaves it as `OCONVNOP` when shape types match structurally. Disassembly (`go tool objdump`) confirms `runtime.typeAssert` is omitted. The returned `error` value keeps the `itab` for `Result[L]` instead of `error`.
- **Local short declaration (`out, failed := f(in); return out, failed`)**: `failed` receives type `Result[L]`, so `return out, failed` enters the `N:N` path (`exprConv` in `reader.go`), which explicitly rewrites `OCONVNOP` to `OCONVIFACE` when `HasShape()` applies on non-empty interfaces. That emits `runtime.typeAssert` and updates the `itab` to `error`.
- **Control cases that preserve identity**: Single-value forwarding (`func(func(I) Result[L]) error { return m(in) }`) uses the `N:N` path and emits `runtime.typeAssert`. Non-generic multi-value forwarding (`func(func(struct{}) (int, Err[valueFailure])) (int, error)`) has no shape types and emits `runtime.typeAssert`.

Keeping the wrong `itab` inside an `error` value breaks identity in non-obvious ways for non-nil errors:

| Check | `directReturn` / `namedAssignReturn` | `localAssignReturn` |
| --- | --- | --- |
| `got == want` (`nil`) | Pass | Pass |
| `got == want` (non-nil) | Fail (`itab` mismatch) | Pass |
| `errors.Is(got, want)` (non-nil) | Fail | Pass |
| Direct assertion `got.(valueFailure)` / `got.(*ptrFailure)` | Fail | Pass |
| `errors.AsType[valueFailure](got)` / `errors.AsType[*ptrFailure](got)` (direct) | Fail | Pass |
| `errors.AsType[*ptrFailure](got)` (wrapped via `fmt.Errorf`) | Pass (via `Unwrap()` re-boxing) | Pass |
| `reflect.TypeOf(got) == reflect.TypeOf(want)` and `errors.As` | Pass (reads underlying `_type`) | Pass |

Note: In this isolated reproducer, the `N:1` bug triggers identically under **both** default optimization (`go test -v .`) and `-gcflags="all=-N -l"` (`go test -gcflags="all=-N -l" -v .`).

## Test Structure & Pass/Fail Behavior

`main_test.go` keeps `go test -v .` and `go test -gcflags="all=-N -l" -v .` green on `go1.27.4-X:nodwarf5` while proving both sides:

- `TestWorkaroundPreservesIdentity`: Exercises `localAssignReturn` and `localAssignSingleReturn` across `nil`, value, pointer, wrapped pointer, and sentinel errors. It asserts standard Go semantics (`==`, `errors.Is`, direct type assertions, `errors.AsType`) and always passes.
- `TestDirectReturnIdentityMismatch`: Exercises `directReturn`, `namedAssignReturn`, and control cases (`control_single`, `control_nongeneric`). For `directReturn` and `namedAssignReturn`, it logs the comparison matrix and asserts the broken Go 1.27.4 behavior (`got != want`, `!errors.Is`, failed concrete type assertions and `errors.AsType` alongside matching `reflect.TypeOf` and `errors.As`). On a Go toolchain where the compiler bug is fixed, `TestDirectReturnIdentityMismatch` will fail because identity is preserved.

## Running the Reproducer

Run from `docs/reproducers/go127-result-identity`:

```bash
go version
go test -v .
go test -gcflags="all=-N -l" -v .
go test -race -count=1 .
```

Observed output on `go version go1.27.4-X:nodwarf5 linux/amd64` (identical for default flags and `-gcflags="all=-N -l"`):

```text
=== RUN   TestWorkaroundPreservesIdentity
--- PASS: TestWorkaroundPreservesIdentity (0.00s)
=== RUN   TestDirectReturnIdentityMismatch
    main_test.go:163: directReturn       got=<nil> want=<nil> sameReflectType=true eq=true errors.Is=true assertVal=false asTypeVal=false assertPtr=false asTypePtr=false
    main_test.go:169: namedAssignReturn  got=<nil> want=<nil> sameReflectType=true eq=true errors.Is=true assertVal=false asTypeVal=false assertPtr=false asTypePtr=false
    main_test.go:163: directReturn       got=go127repro.valueFailure want=go127repro.valueFailure sameReflectType=true eq=false errors.Is=false assertVal=false asTypeVal=false assertPtr=false asTypePtr=false
    main_test.go:169: namedAssignReturn  got=go127repro.valueFailure want=go127repro.valueFailure sameReflectType=true eq=false errors.Is=false assertVal=false asTypeVal=false assertPtr=false asTypePtr=false
    main_test.go:163: directReturn       got=*go127repro.ptrFailure want=*go127repro.ptrFailure sameReflectType=true eq=false errors.Is=false assertVal=false asTypeVal=false assertPtr=false asTypePtr=false
    main_test.go:169: namedAssignReturn  got=*go127repro.ptrFailure want=*go127repro.ptrFailure sameReflectType=true eq=false errors.Is=false assertVal=false asTypeVal=false assertPtr=false asTypePtr=false
    main_test.go:163: directReturn       got=*fmt.wrapError want=*fmt.wrapError sameReflectType=true eq=false errors.Is=false assertVal=false asTypeVal=false assertPtr=false asTypePtr=true
    main_test.go:169: namedAssignReturn  got=*fmt.wrapError want=*fmt.wrapError sameReflectType=true eq=false errors.Is=false assertVal=false asTypeVal=false assertPtr=false asTypePtr=true
    main_test.go:163: directReturn       got=*errors.errorString want=*errors.errorString sameReflectType=true eq=false errors.Is=false assertVal=false asTypeVal=false assertPtr=false asTypePtr=false
    main_test.go:169: namedAssignReturn  got=*errors.errorString want=*errors.errorString sameReflectType=true eq=false errors.Is=false assertVal=false asTypeVal=false assertPtr=false asTypePtr=false
--- PASS: TestDirectReturnIdentityMismatch (0.00s)
PASS
```

## Upstream `golang/go` Issue Template

Use the following minimal test (expected to pass once fixed, fails on Go 1.27.4) when filing upstream against `golang/go`:

````markdown
### Go version

`go version go1.27.4-X:nodwarf5 linux/amd64`

### What did you do?

Minimal reproducer (`repro_test.go`):

```go
package repro

import (
	"errors"
	"testing"
)

type Box[T any] interface{ error }

type myErr struct{ msg string }

func (e myErr) Error() string { return e.msg }

func direct[T any](f func() (int, Box[T])) (int, error) {
	return f()
}

func local[T any](f func() (int, Box[T])) (int, error) {
	n, err := f()
	return n, err
}

func TestMultiReturnInterfaceItab(t *testing.T) {
	want := myErr{"boom"}
	_, gotLocal := local(func() (int, Box[int]) { return 1, want })
	if gotLocal != want {
		t.Fatalf("local: got == want is false")
	}

	_, gotDirect := direct(func() (int, Box[int]) { return 1, want })
	if gotDirect != want {
		t.Errorf("direct: got == want is false (got=%T want=%T)", gotDirect, want)
	}
	if !errors.Is(gotDirect, want) {
		t.Errorf("direct: errors.Is is false")
	}
	if _, ok := gotDirect.(myErr); !ok {
		t.Errorf("direct: type assertion gotDirect.(myErr) failed")
	}
	if _, ok := errors.AsType[myErr](gotDirect); !ok {
		t.Errorf("direct: errors.AsType[myErr] failed")
	}
}
```

### What did you see happen?

`gotLocal` passes all checks, while `gotDirect` fails `gotDirect == want`, `errors.Is(gotDirect, want)`, `gotDirect.(myErr)`, and `errors.AsType[myErr](gotDirect)`, even though `%T` and `reflect.TypeOf(gotDirect)` report `repro.myErr`.

In `cmd/compile/internal/noder/reader.go`, `exprConv` forces `OCONVNOP` to `OCONVIFACE` when `HasShape()` is involved on non-empty interfaces, whereas `multiExpr` (`N:1` tuple conversion) omits that fixup and leaves the `Box[T]` `itab` in the returned `error` value.

### What did you expect to see?

`direct` should emit `runtime.typeAssert` for the `Box[T]` to `error` conversion in `return f()` and pass all identity checks, matching `local`.
````
