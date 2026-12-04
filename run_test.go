package gowuwu

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"slices"
	"testing"
	"time"

	"github.com/gowuwu/gowuwu/internal/channel"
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
	app := New(App{}, ch)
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
	requireError(t, New(App{}).Exec(context.Background()), "nothing to serve")
}

func TestRunPreservesUnrelatedCancellation(t *testing.T) {
	args := os.Args
	t.Cleanup(func() { os.Args = args })
	os.Args = []string{"gowuwu-test"}
	app := New(App{}, &execChannel{
		testChannel: &testChannel{name: "http"},
		serve:       func(context.Context) error { return context.Canceled },
	})
	if err := app.Run(); err != context.Canceled {
		t.Fatalf("Run = %v, want context cancellation", err)
	}
}

func TestRunSignalCancellation(t *testing.T) {
	const env = "GOWUWU_TEST_RUN_SIGNAL"
	if mode := os.Getenv(env); mode != "" {
		unrelated := errors.New("shutdown failure")
		os.Args = []string{"gowuwu-signal-test"}
		app := New(App{}, &execChannel{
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
