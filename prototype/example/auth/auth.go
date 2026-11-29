package auth

import (
	"context"
	"errors"

	"github.com/gowuwu/gowuwu"
)

type User struct{ Name string }

var (
	ErrSignIn   = gowuwu.Unauthenticated("sign in first")
	errNoConfig = errors.New("auth: add auth.Auth[App] to App and auth.Config to NewApp")
)

type Config struct {
	FindUser func(ctx context.Context, token string) (User, error)
}

type Auth[S any] struct{ gowuwu.Ext[S] }

// Metodo della catena: il receiver è un puntatore.
func (a *Auth[S]) SignedIn() *S { return a.Set(signedIn{}) }

// Metodi di c.Ext(): il receiver è un valore.
func (a Auth[S]) User() (User, error) { return user.Get(a.Ctx()) }
func (a Auth[S]) MustUser() User      { return user.Must(a.Ctx()) }

// Per i pacchetti che non conoscono App, e per i test.
func MustUser(ctx context.Context) User                    { return user.Must(ctx) }
func WithUser(ctx context.Context, u User) context.Context { return user.With(ctx, u) }

type signedIn struct{}

// user si calcola solo quando serve, di norma una volta per chiamata.
var user = gowuwu.NewValue(func(c *gowuwu.Call) (User, error) {
	token := c.Meta("Authorization")
	if token == "" {
		return User{}, ErrSignIn
	}
	cfg, ok := c.Find[Config]()
	if !ok {
		return User{}, errNoConfig
	}
	return cfg.FindUser(c, token)
})

// Extend è l'estensione: gira appena l'app viene creata.
func (*Auth[S]) Extend(app *gowuwu.Group) {
	cfg, _ := app.Config[Config]()
	if cfg.FindUser == nil {
		app.Fail("needs auth.Config{FindUser: ...}")
		return
	}
	app.Set(cfg)
	app.Each(func(cmd *gowuwu.Command) error {
		if _, ok := cmd.Find[signedIn](); ok {
			cmd.Errors = append(cmd.Errors, ErrSignIn) // anche in OpenAPI
			cmd.Wrap(func(c *gowuwu.Call, next gowuwu.Next) error { MustUser(c); return next(c) })
		}
		return nil
	})
}
