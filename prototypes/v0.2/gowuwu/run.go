package gowuwu

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"
)

// Run builds and runs the app until it is interrupted, then exits on an error.
func (a *Core[S]) Run() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := a.Exec(ctx, os.Args[1:]...)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

// Exec is Run without process exit. It ends when ctx ends, when everything that was started
// has ended, or at the first error.
func (a *Core[S]) Exec(ctx context.Context, args ...string) error {
	if err := a.Build(); err != nil {
		return err
	}
	k := a.node.core
	if a.node != k.root {
		return errors.New("gowuwu: Run and Exec work only on the whole app, not on a branch or a command")
	}
	inits := k.inits
	if len(args) > 0 && slices.Contains([]string{"help", "--help", "-h"}, args[0]) {
		inits = nil // help must work without a database
	}
	for _, f := range inits {
		stop, err := f(ctx)
		if err != nil {
			return err
		}
		if stop != nil {
			defer func() { // the last one opened closes first
				ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
				defer cancel()
				if err := stop(ctx); err != nil {
					slog.Error("an Init didn't close well", "error", err)
				}
			}()
		}
	}
	if len(args) > 0 || len(k.starts) == 0 {
		for _, m := range k.mains {
			if done, err := m.main(ctx, args); done || err != nil {
				return err
			}
		}
		if len(args) > 0 {
			return fmt.Errorf("unknown arguments: %s", strings.Join(args, " "))
		}
		return errors.New("nothing to run: no channel is connected to any command, and no extension uses Start")
	}
	var idle []string
	for _, c := range k.cmds {
		if len(c.node.on) == 0 {
			idle = append(idle, c.Name)
		}
	}
	if idle != nil {
		slog.Info("these commands have no channel, so only Call can run them", "commands", idle)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ends := make(chan error, len(k.starts))
	for _, s := range k.starts {
		go func() { ends <- s.start(ctx) }()
	}
	var errs error
	var late <-chan time.Time
	done := ctx.Done()
	for left := len(k.starts); left > 0; {
		select {
		case err := <-ends:
			left--
			if err != nil && !errors.Is(err, context.Canceled) {
				errs = errors.Join(errs, err)
				cancel()
			}
		case <-done:
			done, late = nil, time.After(15*time.Second)
		case <-late:
			return errors.Join(errs, errors.New("an extension didn't stop in time"))
		}
	}
	return errs
}
