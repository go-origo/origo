package ops

import (
	"context"
	"errors"
	"testing"
)

func TestLimitMiddleware(t *testing.T) {
	limit := limitMiddleware(2)
	ran := 0
	next := func(context.Context) error { ran++; return nil }
	for i := range 2 {
		if err := limit(t.Context(), struct{}{}, next); err != nil {
			t.Fatalf("call %d = %v", i+1, err)
		}
	}
	err := limit(t.Context(), struct{}{}, next)
	tooMany, ok := errors.AsType[TooManyCalls](err)
	if !ok || tooMany.RetryAfter != 60 || tooMany.Max != 2 {
		t.Fatalf("third call = %#v, want TooManyCalls{RetryAfter: 60, Max: 2}", err)
	}
	if ran != 2 {
		t.Fatalf("next ran %d times, want 2", ran)
	}
}
