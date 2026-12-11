package cron_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/cron"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/web"
)

func emptyCmd(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
	return core.NoOutput{}, nil
}

func requireErrContains(t *testing.T, err error, substr string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error containing %q, got nil", substr)
	}
	if !strings.Contains(err.Error(), substr) {
		t.Fatalf("error %q does not contain %q", err.Error(), substr)
	}
}

func TestAttachFailClosed(t *testing.T) {
	t.Run("invalid schedule fails with source location", func(t *testing.T) {
		app := core.New(channel.Key{}, core.App{}, cron.New(cron.Config{}))
		app.Cron("bad-spec").Command(emptyCmd)
		err := app.Build()
		requireErrContains(t, err, "cron_test.go:")
		requireErrContains(t, err, "invalid cron schedule")
	})

	t.Run("unsatisfiable feb 30 rejected at build", func(t *testing.T) {
		app := core.New(channel.Key{}, core.App{}, cron.New(cron.Config{}))
		app.Cron("0 0 30 2 *").Command(emptyCmd)
		err := app.Build()
		requireErrContains(t, err, "cron_test.go:")
		requireErrContains(t, err, "never triggers")
	})

	t.Run("required normal input field rejected on cron command", func(t *testing.T) {
		type reqIn struct {
			Target string `json:"target" validate:"required"`
		}
		app := core.New(channel.Key{}, core.App{}, cron.New(cron.Config{}))
		app.Cron("@hourly").Command(func(context.Context, reqIn) (core.NoOutput, core.NoErrors) {
			return core.NoOutput{}, nil
		})
		err := app.Build()
		requireErrContains(t, err, "cron_test.go:")
		requireErrContains(t, err, "target: is required")
	})

	t.Run("required normal input in WithCron middleware rejected", func(t *testing.T) {
		type mwIn struct {
			Tenant string `json:"tenant" validate:"required"`
		}
		app := core.New(channel.Key{}, core.App{}, cron.New(cron.Config{}))
		app.WithCron(func(ctx context.Context, _ mwIn, next core.Next) core.NoErrors {
			return next(ctx)
		}).Cron("@hourly").Command(emptyCmd)
		err := app.Build()
		requireErrContains(t, err, "tenant: is required")
	})

	t.Run("cron on branch rejected cleanly", func(t *testing.T) {
		app := core.New(channel.Key{}, core.App{}, cron.New(cron.Config{}))
		app.Cron("@hourly").Branch()
		err := app.Build()
		requireErrContains(t, err, "CRON cannot be used as a Branch prefix")
	})

	t.Run("optional json and outside http header allowed on shared command", func(t *testing.T) {
		type envName string
		type sharedIn struct {
			DryRun bool    `json:"dry_run"`
			Token  string  `http:"header=Authorization" validate:"required"`
			Env    envName `ext:"env"`
		}
		app := core.New(channel.Key{}, core.App{}, web.New(web.Config{}), cron.New(cron.Config{}))
		app.Decorate("env", envName("prod"))
		var saw sharedIn
		cmd := app.HTTP("POST /sync").Cron("@daily").Command(func(_ context.Context, in sharedIn) (core.NoOutput, core.NoErrors) {
			saw = in
			return core.NoOutput{}, nil
		})
		if err := app.Build(); err != nil {
			t.Fatalf("Build error = %v", err)
		}
		if err := cron.Trigger(t.Context(), app, cmd.Info()); err != nil {
			t.Fatalf("Trigger error = %v", err)
		}
		if saw.DryRun || saw.Token != "" || saw.Env != "prod" {
			t.Fatalf("unexpected input on cron trigger: %+v", saw)
		}
	})
}

type cronFailure struct {
	core.Unavailable[cronFailure]
	Detail string `json:"detail"`
}

func wrapCronFailure(err error) error {
	return fmt.Errorf("wrapped: %w", err)
}

func TestWithCronAndErrorIdentity(t *testing.T) {
	valErr := cronFailure{Detail: "db down"}
	wrappedPtrErr := wrapCronFailure(&cronFailure{Detail: "ptr"})
	untypedErr := errors.New("boom")

	type dep struct{ Err error }
	type depIn struct {
		Dep dep `ext:"dep"`
	}

	for _, tc := range []struct {
		name     string
		err      error
		wantCode string
	}{
		{"nil", nil, ""},
		{"value failure", valErr, "cron_failure"},
		{"wrapped pointer failure", wrappedPtrErr, "cron_failure"},
		{"untyped error", untypedErr, "internal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mwSaw   error
				mwOrder []string
				onErrMu sync.Mutex
				onErr   error
				onCmd   *core.Info
			)
			app := core.New(channel.Key{}, core.App{}, cron.New(cron.Config{
				OnError: func(cmd *core.Info, err error) {
					onErrMu.Lock()
					defer onErrMu.Unlock()
					onCmd, onErr = cmd, err
				},
			}))
			app.Decorate("dep", dep{Err: tc.err})
			cmd := app.With(func(ctx context.Context, _ core.NoInput, next core.Next) core.NoErrors {
				mwOrder = append(mwOrder, "all")
				mwSaw = next(ctx)
				return mwSaw
			}).WithCron(func(ctx context.Context, in depIn, next core.Next) core.Err[cronFailure] {
				mwOrder = append(mwOrder, "cron")
				if in.Dep.Err != nil {
					return in.Dep.Err
				}
				return next(ctx)
			}).Cron("@hourly").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				mwOrder = append(mwOrder, core.Current(ctx).Channel)
				return core.NoOutput{}, nil
			})

			trigErr := cron.Trigger(t.Context(), app, cmd.Info())
			if mwSaw != tc.err || !errors.Is(mwSaw, tc.err) {
				t.Fatalf("middleware error identity broken: got %T(%v), want %T(%v)", mwSaw, mwSaw, tc.err, tc.err)
			}
			if tc.err == nil {
				if trigErr != nil || onErr != nil {
					t.Fatalf("unexpected errors: trig=%v onErr=%v", trigErr, onErr)
				}
				if strings.Join(mwOrder, ",") != "all,cron,cron" {
					t.Fatalf("order = %v", mwOrder)
				}
				return
			}
			pubTrig, ok := errors.AsType[*core.Error](trigErr)
			if !ok || pubTrig.Code != tc.wantCode {
				t.Fatalf("Trigger err = %#v, want code %q", trigErr, tc.wantCode)
			}
			if onCmd != cmd.Info() || onErr != tc.err {
				t.Fatalf("OnError got (%v, %v), want (%v, %v)", onCmd, onErr, cmd.Info(), tc.err)
			}
		})
	}
}

func TestConcurrentWebAndCronExec(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	addrCh := make(chan string, 1)
	cronRan := make(chan struct{})
	var cronOnce sync.Once
	var cronHits atomic.Int32

	app := core.New(channel.Key{}, core.App{},
		web.New(web.Config{
			Addr: "127.0.0.1:0",
			OnReady: func(addr string) {
				addrCh <- addr
			},
		}),
		cron.New(cron.Config{}),
	)
	app.HTTP("GET /health").Command(func(context.Context, core.NoInput) (string, core.NoErrors) {
		return "ok", nil
	})
	app.Cron("@every 10ms").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
		if cronHits.Add(1) >= 1 {
			cronOnce.Do(func() { close(cronRan) })
		}
		return core.NoOutput{}, nil
	})

	execDone := make(chan error, 1)
	go func() {
		execDone <- app.Exec(ctx)
	}()

	var addr string
	select {
	case addr = <-addrCh:
	case <-time.After(2 * time.Second):
		t.Fatal("web server did not become ready")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/health", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("HTTP GET /health failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "ok") {
		t.Fatalf("unexpected HTTP response: %d %q", resp.StatusCode, body)
	}

	select {
	case <-cronRan:
	case <-time.After(2 * time.Second):
		t.Fatal("cron job did not fire while web server was running")
	}

	cancel()
	select {
	case err := <-execDone:
		if err != nil {
			t.Fatalf("app.Exec returned %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("app.Exec did not exit after cancellation")
	}
}

type transformedCronInput struct {
	Count int `json:"count" validate:"min=1"`
}

func (in *transformedCronInput) InTransform(context.Context) error {
	in.Count = 1
	return nil
}

func TestCronZeroInputValidation(t *testing.T) {
	t.Run("builtin rules", func(t *testing.T) {
		type input struct {
			Count int `json:"count" validate:"min=1"`
		}
		app := core.New(channel.Key{}, core.App{}, cron.New(cron.Config{}))
		app.Cron("@daily").Command(func(context.Context, input) (core.NoOutput, core.NoErrors) {
			return core.NoOutput{}, nil
		})
		requireErrContains(t, app.Build(), "count:")
	})
	t.Run("input transform can populate a field", func(t *testing.T) {
		app := core.New(channel.Key{}, core.App{}, cron.New(cron.Config{}))
		cmd := app.Cron("@daily").Command(func(context.Context, transformedCronInput) (core.NoOutput, core.NoErrors) {
			return core.NoOutput{}, nil
		})
		if err := cron.Trigger(t.Context(), app, cmd.Info()); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("cross-field rule can depend on a resolver", func(t *testing.T) {
		type input struct {
			Limit int `ext:"limit"`
			Count int `json:"count" validate:"ltfield=Limit"`
		}
		app := core.New(channel.Key{}, core.App{}, cron.New(cron.Config{}))
		app.Decorate("limit", 1)
		cmd := app.Cron("@daily").Command(func(context.Context, input) (core.NoOutput, core.NoErrors) {
			return core.NoOutput{}, nil
		})
		if err := cron.Trigger(t.Context(), app, cmd.Info()); err != nil {
			t.Fatal(err)
		}
	})
}
