package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/go-origo/origo/internal/channel"
)

type execChannel struct {
	*testChannel
	help  func([]string) bool
	main  func(context.Context, []string) (bool, error)
	serve func(context.Context) error
}

func (c *execChannel) Help(_ channel.Key, args []string) bool {
	return c.help != nil && c.help(args)
}

func (c *execChannel) Main(_ channel.Key, ctx context.Context, args []string) (bool, error) {
	if c.main == nil {
		return false, nil
	}
	return c.main(ctx, args)
}

func (c *execChannel) Serve(_ channel.Key, ctx context.Context) error {
	return c.serve(ctx)
}

func TestExecRouting(t *testing.T) {
	failed := errors.New("command error")
	ch := &execChannel{
		testChannel: &testChannel{name: "cli"},
		help:        func(args []string) bool { return slices.Equal(args, []string{"--help"}) },
		main: func(_ context.Context, args []string) (bool, error) {
			if slices.Equal(args, []string{"fail"}) {
				return true, failed
			}
			return false, nil
		},
		serve: func(ctx context.Context) error { return ctx.Err() },
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	app := New(channel.Key{}, App{}, ch)
	if err := app.Exec(ctx, "--help"); err != nil {
		t.Fatal(err)
	}
	if err := app.Exec(ctx, "fail"); err != failed {
		t.Fatalf("Exec = %v, want command error", err)
	}
	if err := app.Exec(ctx, "nobody", "home"); ExitCode(err) != 2 {
		t.Fatalf("Exec = %v, want exit code 2", err)
	} else if e, ok := errors.AsType[*Error](err); !ok || e.Code != "unknown_command" || e.Message != "unknown command: nobody home" {
		t.Fatalf("unexpected unknown command error %#v", err)
	}
	if err := app.Exec(ctx); err != context.Canceled {
		t.Fatalf("Exec = %v, want context cancellation", err)
	}
	requireError(t, New(channel.Key{}, App{}).Exec(context.Background()), "nothing to serve")

	helpShown := false
	cliOnly := New(channel.Key{}, App{}, &helpOnlyChannel{
		testChannel: &testChannel{name: "cli"},
		help: func(args []string) bool {
			helpShown = slices.Equal(args, []string{"--help"})
			return helpShown
		},
	})
	if err := cliOnly.Exec(context.Background()); err != nil || !helpShown {
		t.Fatalf("cli-only Exec() = (%v, helpShown=%v), want (nil, true)", err, helpShown)
	}
}

type helpOnlyChannel struct {
	*testChannel
	help func([]string) bool
}

func (c *helpOnlyChannel) Help(_ channel.Key, args []string) bool {
	return c.help != nil && c.help(args)
}

func TestRunPreservesUnrelatedCancellation(t *testing.T) {
	args := os.Args
	t.Cleanup(func() { os.Args = args })
	os.Args = []string{"origo-test"}
	app := New(channel.Key{}, App{}, &execChannel{
		testChannel: &testChannel{name: "http"},
		serve:       func(context.Context) error { return context.Canceled },
	})
	if err := app.Run(); err != context.Canceled {
		t.Fatalf("Run = %v, want context cancellation", err)
	}
}

func TestRunSignalCancellation(t *testing.T) {
	const env = "ORIGO_TEST_RUN_SIGNAL"
	if mode := os.Getenv(env); mode != "" {
		unrelated := errors.New("shutdown failure")
		os.Args = []string{"origo-signal-test"}
		app := New(channel.Key{}, App{}, &execChannel{
			testChannel: &testChannel{name: "http"},
			serve: func(ctx context.Context) error {
				proc, err := os.FindProcess(os.Getpid())
				if err != nil {
					return err
				}
				if err := proc.Signal(os.Interrupt); err != nil {
					return err
				}
				<-ctx.Done()
				if mode == "joined error" {
					return errors.Join(ctx.Err(), unrelated)
				}
				return ctx.Err()
			},
		})
		err := app.Run()
		if mode == "graceful" && err != nil || mode == "joined error" && !errors.Is(err, unrelated) {
			t.Fatalf("Run returned %v after signal in %s mode", err, mode)
		}
		return
	}
	for _, mode := range []string{"graceful", "joined error"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRunSignalCancellation$")
			cmd.Env = append(os.Environ(), env+"="+mode)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("signal subprocess: %v\n%s", err, out)
			}
		})
	}
}

func TestExecMultiServer(t *testing.T) {
	t.Run("parent cancel stops all servers", func(t *testing.T) {
		var started sync.WaitGroup
		started.Add(2)
		app := New(channel.Key{}, App{},
			&execChannel{
				testChannel: &testChannel{name: "http"},
				serve: func(ctx context.Context) error {
					started.Done()
					<-ctx.Done()
					return nil
				},
			},
			&execChannel{
				testChannel: &testChannel{name: "cron"},
				serve: func(ctx context.Context) error {
					started.Done()
					<-ctx.Done()
					return ctx.Err()
				},
			},
		)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- app.Exec(ctx) }()
		started.Wait()
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("Exec = %v, want context.Canceled", err)
		}
	})

	t.Run("sibling failure cancels other servers and ignores sibling cancel", func(t *testing.T) {
		errBoom := errors.New("listen failed")
		var ready sync.WaitGroup
		ready.Add(2)
		app := New(channel.Key{}, App{},
			&execChannel{
				testChannel: &testChannel{name: "http"},
				serve: func(context.Context) error {
					ready.Done()
					ready.Wait()
					return errBoom
				},
			},
			&execChannel{
				testChannel: &testChannel{name: "cron"},
				serve: func(ctx context.Context) error {
					ready.Done()
					<-ctx.Done()
					return fmt.Errorf("cron stopped: %w", ctx.Err())
				},
			},
		)
		err := app.Exec(context.Background())
		if !errors.Is(err, errBoom) || errors.Is(err, context.Canceled) {
			t.Fatalf("Exec = %v, want %v without context.Canceled", err, errBoom)
		}
	})

	t.Run("sibling shutdown error is preserved", func(t *testing.T) {
		errPrimary := errors.New("primary failed")
		errShutdown := errors.New("flush failed")
		var ready sync.WaitGroup
		ready.Add(2)
		app := New(channel.Key{}, App{},
			&execChannel{
				testChannel: &testChannel{name: "http"},
				serve: func(context.Context) error {
					ready.Done()
					ready.Wait()
					return errPrimary
				},
			},
			&execChannel{
				testChannel: &testChannel{name: "cron"},
				serve: func(ctx context.Context) error {
					ready.Done()
					<-ctx.Done()
					return errors.Join(ctx.Err(), errShutdown)
				},
			},
		)
		err := app.Exec(context.Background())
		if !errors.Is(err, errPrimary) || !errors.Is(err, errShutdown) {
			t.Fatalf("Exec = %v, want both primary and shutdown errors", err)
		}
	})

	t.Run("unexpected first context.Canceled is preserved", func(t *testing.T) {
		var ready sync.WaitGroup
		ready.Add(2)
		app := New(channel.Key{}, App{},
			&execChannel{
				testChannel: &testChannel{name: "http"},
				serve: func(context.Context) error {
					ready.Done()
					ready.Wait()
					return context.Canceled
				},
			},
			&execChannel{
				testChannel: &testChannel{name: "cron"},
				serve: func(ctx context.Context) error {
					ready.Done()
					<-ctx.Done()
					return ctx.Err()
				},
			},
		)
		if err := app.Exec(context.Background()); !errors.Is(err, context.Canceled) {
			t.Fatalf("Exec = %v, want context.Canceled", err)
		}
	})

	t.Run("early nil server cancels its sibling", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		app := New(channel.Key{}, App{},
			&execChannel{
				testChannel: &testChannel{name: "http"},
				serve:       func(context.Context) error { return nil },
			},
			&execChannel{
				testChannel: &testChannel{name: "cron"},
				serve: func(ctx context.Context) error {
					<-ctx.Done()
					return ctx.Err()
				},
			},
		)
		err := app.Exec(ctx)
		requireError(t, err, "stopped before shutdown")
		if ctx.Err() != nil || errors.Is(err, context.Canceled) {
			t.Fatalf("Exec = %v, parent = %v", err, ctx.Err())
		}
	})
}
