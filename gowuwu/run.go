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

// Run is Exec with the arguments of the program, until SIGINT or SIGTERM.
func (c *Core[S]) Run() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	context.AfterFunc(ctx, stop) // a second signal ends the program now
	err := c.Exec(ctx, os.Args[1:]...)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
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
		return fmt.Errorf("unknown command: %s", strings.Join(args, " "))
	}
	for _, ch := range c.n.channels {
		if s, ok := ch.(server); ok {
			return s.Serve(k, ctx)
		}
	}
	return errors.New("gowuwu: nothing to serve: use a command, or pass web.New to New")
}
