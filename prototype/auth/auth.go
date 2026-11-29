// Package auth gives commands the user who is calling.
package auth

import (
	"context"
	"errors"

	"github.com/gowuwu/gowuwu"
)

type User struct{ Name string }

var ErrSignIn = gowuwu.Unauthenticated("sign in first")

// Config is for gowuwu.NewApp. FindUser is required: it finds a user from the Authorization
// metadata, and returns ErrSignIn if there is no such user.
type Config struct {
	FindUser func(ctx context.Context, token string) (User, error)
}

// Auth adds .SignedIn to the chain, and User and MustUser to c.Ext().
type Auth[S any] struct{ gowuwu.Ext[S] }

// SignedIn stops everything below if there is no user.
func (a *Auth[S]) SignedIn() *S { return a.Set(signedIn{}) }

// User returns the user, or ErrSignIn.
func (a Auth[S]) User() (User, error) { return user.Get(a.Ctx()) }

// MustUser returns the user, or stops the command with ErrSignIn.
func (a Auth[S]) MustUser() User { return user.Must(a.Ctx()) }

// MustUser is c.Ext().MustUser() for packages that don't know your App.
func MustUser(ctx context.Context) User { return user.Must(ctx) }

// WithUser sets a user that is already known, for app.Call and for tests.
func WithUser(ctx context.Context, u User) context.Context { return user.With(ctx, u) }

type signedIn struct{}

var errNoConfig = errors.New("auth: add auth.Auth[App] to App, and auth.Config{FindUser: ...} to gowuwu.NewApp")

var user = gowuwu.NewValue(func(c *gowuwu.Call) (User, error) {
	token := c.Meta("Authorization")
	if token == "" {
		return User{}, ErrSignIn
	}
	if cfg, ok := c.Find[Config](); ok {
		return cfg.FindUser(c, token)
	}
	return User{}, errNoConfig
})

func (*Auth[S]) Extend(app *gowuwu.Group) {
	cfg, _ := app.Config[Config]()
	if cfg.FindUser == nil {
		app.Fail("needs auth.Config{FindUser: ...}")
		return
	}
	app.Set(cfg) // for the user of each call
	app.Each(func(cmd *gowuwu.Command) error {
		if _, ok := cmd.Find[signedIn](); ok {
			cmd.Errors = append(cmd.Errors, ErrSignIn) // for every document, such as OpenAPI
			cmd.Wrap(func(c *gowuwu.Call, next gowuwu.Next) error { MustUser(c); return next(c) })
		}
		return nil
	})
}
