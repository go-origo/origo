package main

import (
	"context"

	"example.com/auth"
	"github.com/gowuwu/gowuwu"
	"layouts/split/app"
	"layouts/split/notes"
	"layouts/split/todos"
)

func findUser(_ context.Context, token string) (auth.User, error) {
	return auth.User{Name: token}, nil
}

func newServer() *app.App {
	server := gowuwu.NewApp[app.App](auth.Config{FindUser: findUser})
	server.Add(new(todos.Todos).Create).Post("/todos")
	server.Add(notes.Create).Post("/notes")
	return server
}

func main() { newServer().Run() }
