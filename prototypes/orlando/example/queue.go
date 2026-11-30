package main

import (
	"context"
	"encoding/json"

	"example.com/todoapp/app"
	"example.com/todoapp/auth"
	"example.com/todoapp/todos"
	"github.com/gowuwu/gowuwu"
)

// Message is what the queue's own library gives. Token comes from its headers, not from Data.
type Message struct {
	Token string
	Data  []byte
}

// fromQueue reads a queue without a channel: Start runs it, and Call applies the rules and
// the validation.
func fromQueue(subscribe func(ctx context.Context, handle func(Message) error) error) func(*app.App) {
	return func(a *app.App) {
		a.Start(func(ctx context.Context) error {
			return subscribe(ctx, func(msg Message) error {
				var in todos.NewTodo
				if err := json.Unmarshal(msg.Data, &in); err != nil {
					return err
				}
				ctx := gowuwu.WithInput(ctx, auth.Credentials{Token: msg.Token})
				_, err := a.Call(ctx, todos.TodoCommands.Create, in)
				return err
			})
		})
	}
}
