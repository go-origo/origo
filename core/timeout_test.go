package core

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/go-origo/origo/internal/channel"
)

func TestTimeoutNormalAndExpired(t *testing.T) {
	app := New(channel.Key{}, App{}, &testChannel{name: "http"}, &testChannel{name: "cli"})
	fast := app.HTTP("GET /fast").CLI("fast").Timeout(time.Second).Command(func(ctx context.Context, _ NoInput) (string, NoErrors) {
		if _, ok := ctx.Deadline(); !ok {
			return "", errors.New("expected deadline on context")
		}
		return "ok", nil
	})
	slow := app.HTTP("GET /slow").CLI("slow").Timeout(20 * time.Millisecond).Command(func(ctx context.Context, _ NoInput) (string, NoErrors) {
		<-ctx.Done()
		return "", ctx.Err()
	})
	wrapped := app.HTTP("GET /wrapped").Timeout(20 * time.Millisecond).Command(func(ctx context.Context, _ NoInput) (string, NoErrors) {
		<-ctx.Done()
		return "", fmt.Errorf("downstream: %w", ctx.Err())
	})
	requireBuild(t, app)

	// Verify declared error appears in views for OpenAPI and channels.
	for _, ch := range []string{"", "http", "cli"} {
		v, ok := slow.Info().For(ch)
		if !ok {
			t.Fatalf("missing view %q", ch)
		}
		if len(v.Errors) != 1 || v.Errors[0].Category != CategoryTimeout || v.Errors[0].Code != "timeout" || v.Errors[0].Message != "request timed out" {
			t.Fatalf("view %q errors = %+v", ch, v.Errors)
		}
	}

	if got, err := fast.Call(t.Context(), NoInput{}); err != nil || got != "ok" {
		t.Fatalf("fast Call = %q, %v", got, err)
	}
	if got, err := fast.Info().Run(channel.Key{}, t.Context(), "http", channel.Request{}); err != nil || got != "ok" {
		t.Fatalf("fast Run = %v, %v", got, err)
	}

	for _, tc := range []struct {
		name string
		cmd  *Command[NoInput, string]
	}{
		{"direct", slow},
		{"wrapped", wrapped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.cmd.Call(t.Context(), NoInput{})
			e, ok := errors.AsType[*Error](err)
			if !ok || e.Category != CategoryTimeout || e.Code != "timeout" || e.Message != "request timed out" || ExitCode(err) != 9 {
				t.Fatalf("Call err = %#v", err)
			}
			_, pub := tc.cmd.Info().Run(channel.Key{}, t.Context(), "http", channel.Request{})
			pe, ok := errors.AsType[*Error](pub)
			if !ok || pe.Category != CategoryTimeout || pe.Code != "timeout" || pe.Message != "request timed out" || ExitCode(pub) != 9 {
				t.Fatalf("Run err = %#v", pub)
			}
		})
	}
}

func TestTimeoutParentCancellationAndNonDeadlineErrors(t *testing.T) {
	otherErr := errors.New("storage failure")
	app := New(channel.Key{}, App{}, &testChannel{name: "http"})
	waitDone := app.HTTP("GET /wait").Timeout(time.Second).Command(func(ctx context.Context, _ NoInput) (NoOutput, NoErrors) {
		<-ctx.Done()
		return NoOutput{}, ctx.Err()
	})
	otherAfterTimeout := app.HTTP("GET /other").Timeout(15 * time.Millisecond).Command(func(ctx context.Context, _ NoInput) (NoOutput, NoErrors) {
		<-ctx.Done()
		return NoOutput{}, otherErr
	})
	requireBuild(t, app)

	// Parent cancellation must not be misclassified as a timeout.
	pctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(15*time.Millisecond, cancel)
	if _, err := waitDone.Call(pctx, NoInput{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("parent cancel Call err = %v, want context.Canceled", err)
	}
	pctx2, cancel2 := context.WithCancel(t.Context())
	time.AfterFunc(15*time.Millisecond, cancel2)
	if _, err := waitDone.Info().Run(channel.Key{}, pctx2, "http", channel.Request{}); err != Internal {
		t.Fatalf("parent cancel Run err = %v, want Internal", err)
	}

	// Earlier parent deadline must not be misclassified as this Timeout middleware firing.
	dctx, dcancel := context.WithTimeout(t.Context(), 15*time.Millisecond)
	defer dcancel()
	if _, err := waitDone.Call(dctx, NoInput{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("parent deadline Call err = %v, want context.DeadlineExceeded", err)
	} else if e, ok := errors.AsType[*Error](err); ok && e.Code == "timeout" {
		t.Fatalf("parent deadline misclassified as Timeout error: %#v", e)
	}

	// Non-deadline error returned after timeout expires passes through untouched.
	if _, err := otherAfterTimeout.Call(t.Context(), NoInput{}); err != otherErr {
		t.Fatalf("other error = %v, want %v", err, otherErr)
	}
}

func TestTimeoutBranchNestedAndBuildValidation(t *testing.T) {
	app := New(channel.Key{}, App{}, &testChannel{name: "http"})
	api := app.HTTP("/api").Timeout(time.Second).Branch()
	inner := api.HTTP("GET /inner").Timeout(15 * time.Millisecond).Command(func(ctx context.Context, _ NoInput) (NoOutput, NoErrors) {
		<-ctx.Done()
		return NoOutput{}, ctx.Err()
	})
	outer := app.HTTP("GET /outer").Command(func(ctx context.Context, _ NoInput) (NoOutput, NoErrors) {
		_, err := inner.Call(ctx, NoInput{})
		return NoOutput{}, err
	})
	requireBuild(t, app)

	// Nested Timeout deduplicates the declared error cleanly and fires the inner timeout.
	v, _ := inner.Info().For("http")
	if len(v.Errors) != 1 || v.Errors[0].Code != "timeout" {
		t.Fatalf("nested Timeout errors = %+v", v.Errors)
	}
	_, err := inner.Info().Run(channel.Key{}, t.Context(), "http", channel.Request{})
	if e, ok := errors.AsType[*Error](err); !ok || e.Category != CategoryTimeout || e.Code != "timeout" {
		t.Fatalf("nested Timeout Run err = %#v", err)
	}
	// A nested Call timeout inside an outer command without Timeout must not leak publicly.
	if _, err := outer.Info().Run(channel.Key{}, t.Context(), "http", channel.Request{}); err != Internal {
		t.Fatalf("outer Run err = %v, want Internal", err)
	}

	bad := New(channel.Key{}, App{})
	bad.Timeout(0).Command(emptyCommand)
	bad.Timeout(-time.Second).Command(emptyCommand)
	buildErr := bad.Build()
	requireError(t, buildErr, "Timeout needs a positive duration")
	requireError(t, buildErr, "timeout_test.go:")
}

func TestTimeoutConcurrent(t *testing.T) {
	type in struct {
		Sleep time.Duration `json:"sleep"`
	}
	app := New(channel.Key{}, App{})
	cmd := app.Timeout(25 * time.Millisecond).Command(func(ctx context.Context, req in) (string, NoErrors) {
		timer := time.NewTimer(req.Sleep)
		defer timer.Stop()
		select {
		case <-timer.C:
			return "done", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	})
	requireBuild(t, app)

	var wg sync.WaitGroup
	for i := range 32 {
		wg.Go(func() {
			if i%2 == 0 {
				got, err := cmd.Call(t.Context(), in{Sleep: time.Millisecond})
				if err != nil || got != "done" {
					t.Errorf("fast call %d = %q, %v", i, got, err)
				}
				return
			}
			_, err := cmd.Call(t.Context(), in{Sleep: 200 * time.Millisecond})
			if e, ok := errors.AsType[*Error](err); !ok || e.Category != CategoryTimeout || e.Code != "timeout" {
				t.Errorf("slow call %d err = %#v", i, err)
			}
		})
	}
	wg.Wait()
}
