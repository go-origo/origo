package main

import (
	"context"

	"example.com/auth"
	"example.com/lang"
	"example.com/timeout"
	trpc "example.com/trpchttp"
	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/web"
)

type App struct {
	gowuwu.App[App]
	web.Routes[App]
	trpc.Procedures[App] // .Query, .Mutation, .Subscription
	timeout.Timeouts[App]
	auth.Auth[App]
	lang.Langs[App]
}

type Ctx[In any] = gowuwu.AppCtx[App, In]

func newApp(todos *Todos) *App {
	app := gowuwu.NewApp[App](auth.Config{FindUser: findUser})

	app.Add(todos.List).Query().Doc("Lists every todo.")
	app.Add(todos.Get).Get("/todos/{id}").Query().Errors(ErrNotFound)
	app.Add(todos.Create).Post("/todos").Mutation().SignedIn().Errors(ErrFull)
	app.Add(todos.Clear).Mutation()
	app.Add(todos.Watch).Subscription().SignedIn().Timeout(0)

	app.Mount("/trpc/", app.TRPCHandler())
	return app
}

func findUser(_ context.Context, token string) (auth.User, error) {
	if token != "ada" {
		return auth.User{}, auth.ErrSignIn
	}
	return auth.User{Name: "ada"}, nil
}

func main() { newApp(newTodos()).Run() }
