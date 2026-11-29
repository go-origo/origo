// Package auth adds .SignedIn(), c.Ext().MustUser() and the commands to sign in and to see who
// you are. It knows no channel: the app chooses where its commands go.
package auth

import (
	"context"

	"github.com/gowuwu/gowuwu"
)

type User struct{ Name string }

type Config struct {
	FindUser func(ctx context.Context, token string) (User, error)
	Login    func(ctx context.Context, name, password string) (token string, err error)
}

type SignInFirst struct {
	gowuwu.Unauthenticated[SignInFirst]
}

// ---- methods for the chain and for commands

type Auth[S any] struct{ gowuwu.Ext[S] }

func (a *Auth[S]) SignedIn() *S {
	return a.Wrap(func(c *gowuwu.Call, next gowuwu.Next) error {
		if _, err := user.Get(c); err != nil {
			return err
		}
		return next(c)
	}, SignInFirst{})
}

func (a Auth[S]) MustUser() User { return user.Must(a.Ctx()) }

func WithUser(ctx context.Context, u User) context.Context { return user.With(ctx, u) }

var user = gowuwu.NewValue(func(c *gowuwu.Call) (User, error) {
	token := c.Meta("Authorization")
	if token == "" {
		return User{}, SignInFirst{}
	}
	return c.Config[Config]().FindUser(c, token)
})

// ---- everything else it adds

func (*Auth[S]) Setup(a *gowuwu.App) {
	cfg := a.Config[Config]()
	if cfg.FindUser == nil {
		a.Fail("needs auth.Config{FindUser: ...}")
	}
	if cfg.Login != nil {
		a.Use(commands)
	}
}

// App is this package's own app: the core and its own methods.
type App struct {
	gowuwu.Core[App]
	Auth[App]
}

type Ctx[In any] = gowuwu.AppCtx[App, In]

func commands(a *App) {
	a.Bind[SessionCommands](session{a.Config[Config]()})
	a.Add(SessionCommands.SignIn)
	a.Add(SessionCommands.Me).SignedIn()
}

type SessionCommands interface {
	SignIn(c *Ctx[Credentials]) (Token, gowuwu.Err[WrongPassword])
	Me(c *Ctx[gowuwu.NoInput]) (User, gowuwu.NoErrors)
}

type Credentials struct {
	Name     string `validate:"required"`
	Password string `validate:"required"`
}

type Token struct{ Token string }

type WrongPassword struct {
	gowuwu.Unauthenticated[WrongPassword]
}

type session struct{ cfg Config }

func (s session) SignIn(c *Ctx[Credentials]) (Token, gowuwu.Err[WrongPassword]) {
	token, err := s.cfg.Login(c, c.In.Name, c.In.Password)
	return Token{token}, err
}

func (s session) Me(c *Ctx[gowuwu.NoInput]) (User, gowuwu.NoErrors) {
	return c.Ext().MustUser(), nil
}
