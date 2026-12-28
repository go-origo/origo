package sentry

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"syscall"
	"testing"

	"github.com/go-origo/origo/core"
)

type fullError struct{ disk string }

func (e *fullError) Error() string { return e.disk + " is full" }

type sqlError struct{ state string }

func (*sqlError) Error() string      { return "the statement failed" }
func (e *sqlError) SQLState() string { return e.state }

type liteError struct{}

func (liteError) Error() string { return "constraint failed" }
func (liteError) Code() int     { return 2067 }

func TestInnermostKind(t *testing.T) {
	typed := &fullError{"a"}
	for _, c := range []struct {
		err  error
		want string
	}{
		{typed, "*sentry.fullError"},
		{fmt.Errorf("import: %w", errors.Join(typed, errors.New("b"))), "*sentry.fullError"},
		{&core.PanicError{Value: typed}, "*sentry.fullError"},
		{&core.PanicError{Value: "boom"}, ""},
		{&core.PanicError{Value: nilPointer()}, ""},
		{errors.New("a"), ""},
		{fmt.Errorf("a %d", 1), ""},
		{fmt.Errorf("a: %w", errors.New("b")), ""},
		{fmt.Errorf("load: %w", &fs.PathError{Op: "open", Path: "x", Err: syscall.ENOENT}), "syscall.Errno 2"},
		{&sqlError{"42601"}, "*sentry.sqlError 42601"},
		{liteError{}, "sentry.liteError 2067"},
		{context.DeadlineExceeded, "context.deadlineExceededError"},
	} {
		if got := innermostKind(c.err); got != c.want {
			t.Errorf("innermostKind(%#v) = %q, want %q", c.err, got, c.want)
		}
	}
}

func nilPointer() (err any) {
	defer func() { err = recover() }()
	var e *fullError
	return e.disk
}
