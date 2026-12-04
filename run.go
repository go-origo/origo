package gowuwu

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/gowuwu/gowuwu/internal/channel"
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
	for _, ch := range c.n.channels {
		if s, ok := ch.(server); ok {
			return s.Serve(k, ctx)
		}
	}
	return errors.New("gowuwu: nothing to serve: use a command, or pass web.New to New")
}
