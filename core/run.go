package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"

	"github.com/go-origo/origo/internal/channel"
)

// What a channel can also do. Every method asks for a Key, so only channels can have them.
type (
	helper interface {
		Help(channel.Key, []string) bool
	}
	mainer interface {
		Main(channel.Key, context.Context, []string) (bool, error)
	}
	server interface {
		Serve(channel.Key, context.Context) error
	}
)

// Run executes with the program arguments and shuts down on SIGINT or SIGTERM.
func (c *Core[S]) Run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(ctx, stop)
	err := c.Exec(ctx, os.Args[1:]...)
	if ctx.Err() == context.Canceled && context.Cause(ctx) != context.Canceled && onlyCanceled(err) {
		return nil
	}
	return err
}

// A joined error can contain both cancellation and an unrelated failure.
func onlyCanceled(err error) bool {
	switch e := err.(type) {
	case interface{ Unwrap() []error }:
		children := e.Unwrap()
		if len(children) == 0 {
			return false
		}
		for _, child := range children {
			if !onlyCanceled(child) {
				return false
			}
		}
		return true
	case interface{ Unwrap() error }:
		if child := e.Unwrap(); child != nil {
			return onlyCanceled(child)
		}
	}
	return errors.Is(err, context.Canceled)
}

// Exec runs one command of the CLI. Without arguments, it serves until ctx ends.
func (c *Core[S]) Exec(ctx context.Context, args ...string) error {
	if err := c.Build(); err != nil {
		return err
	}
	k := channel.Key{}
	for _, ch := range c.n.channels {
		if h, ok := ch.(helper); ok && h.Help(k, args) {
			return nil
		}
	}
	if len(args) > 0 {
		for _, ch := range c.n.channels {
			if m, ok := ch.(mainer); ok {
				if done, err := m.Main(k, ctx, args); done || err != nil {
					return err
				}
			}
		}
		return ChannelError(k, CategoryInvalid, "unknown_command", fmt.Sprintf("unknown command: %s", strings.Join(args, " ")))
	}
	var servers []server
	for _, ch := range c.n.channels {
		if s, ok := ch.(server); ok {
			servers = append(servers, s)
		}
	}
	switch len(servers) {
	case 0:
		for _, ch := range c.n.channels {
			if h, ok := ch.(helper); ok && h.Help(k, []string{"--help"}) {
				return nil
			}
		}
		return errors.New("origo: nothing to serve: use a command, or add an HTTP channel (origo.Config.HTTP or web.New)")
	case 1:
		c.n.stopping.Store(&ctx)
		return servers[0].Serve(k, ctx)
	default:
		serveCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		c.n.stopping.Store(&serveCtx)
		var (
			mu            sync.Mutex
			siblingFailed bool
			errs          = make([]error, len(servers))
			wg            sync.WaitGroup
		)
		for i, srv := range servers {
			wg.Go(func() {
				err := srv.Serve(k, serveCtx)
				mu.Lock()
				defer mu.Unlock()
				if err == nil {
					if serveCtx.Err() != nil {
						return
					}
					err = fmt.Errorf("origo: server %T stopped before shutdown", srv)
				}
				causedBySibling := siblingFailed && ctx.Err() == nil && onlyCanceled(err)
				if !causedBySibling {
					errs[i] = err
					siblingFailed = true
					cancel()
				}
			})
		}
		wg.Wait()
		return errors.Join(errs...)
	}
}
