package sentry

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/go-origo/origo/core"
)

type fullError struct{ disk string }

func (e *fullError) Error() string { return e.disk + " is full" }

func TestInnermostType(t *testing.T) {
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
		{context.DeadlineExceeded, "context.deadlineExceededError"},
	} {
		if got := innermostType(c.err); got != c.want {
			t.Errorf("innermostType(%#v) = %q, want %q", c.err, got, c.want)
		}
	}
}

func nilPointer() (err any) {
	defer func() { err = recover() }()
	var e *fullError
	return e.disk
}
