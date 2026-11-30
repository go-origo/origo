package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"example.com/playground/app"
	"example.com/playground/auth"
	"example.com/playground/todos"
	"github.com/gowuwu/gowuwu"
)

// message is a file in the inbox folder. Token stands for a header of the queue: it is not in
// the data, and a "token" inside the data doesn't sign in.
type message struct {
	Token string          `json:"token"`
	Data  json.RawMessage `json:"data"`
}

// inbox reads a queue without a channel: Start runs it, and Call applies the rules and the
// validation. ponytail: polls a folder every second, a real app subscribes to its queue.
func inbox(dir string) func(*app.App) {
	return func(a *app.App) {
		a.Start(func(ctx context.Context) error {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return err
			}
			tick := time.NewTicker(time.Second)
			defer tick.Stop()
			for {
				files, _ := filepath.Glob(filepath.Join(dir, "*.json"))
				for _, f := range files {
					err := handle(ctx, a, f)
					slog.Info("inbox", "file", filepath.Base(f), "err", err)
					_ = os.Rename(f, f+".done")
				}
				select {
				case <-ctx.Done():
					return nil
				case <-tick.C:
				}
			}
		})
	}
}

func handle(ctx context.Context, a *app.App, file string) error {
	b, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	var msg message
	var in todos.NewTodo
	if err := json.Unmarshal(b, &msg); err != nil {
		return err
	}
	if err := json.Unmarshal(msg.Data, &in); err != nil {
		return err
	}
	ctx = gowuwu.WithInput(ctx, auth.Credentials{Token: msg.Token})
	_, err = a.Call(ctx, todos.TodoCommands.Create, in)
	return err
}
