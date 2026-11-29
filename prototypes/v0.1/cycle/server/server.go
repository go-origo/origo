package server

import (
	"cycle/todos"
	"github.com/gowuwu/gowuwu"
)

type App struct{ gowuwu.App[App] }

type Ctx[In any] = gowuwu.AppCtx[App, In]

func New() *App { return gowuwu.NewApp[App]().Add(todos.Create) }
