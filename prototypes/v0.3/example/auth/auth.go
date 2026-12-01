// Package auth is an example of an external extension. It adds .WithAuth() and .WithRole(),
// and the values ext:"auth" of type User and *User. It imports no channel.
package auth

import (
	"context"
	"errors"
	"slices"

	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/openapi"
)

type User struct {
	Name string `json:"name"`
	Role string `json:"role"`
}

type Config struct {
	FindUser func(ctx context.Context, token string) (User, error)
}

type (
	SignInFirst struct {
		gowuwu.Unauthenticated[SignInFirst]
	}
	WrongRole struct{ gowuwu.Forbidden[WrongRole] }
)

type Auth[S any] struct {
	gowuwu.Ext[S]
	cfg Config
}

func New[S any](cfg Config) Auth[S] { return Auth[S]{cfg: cfg} }

// Setup runs once. The framework must know what is registered here.
func (a *Auth[S]) Setup(app *gowuwu.App) error {
	if a.cfg.FindUser == nil {
		return errors.New("needs auth.Config{FindUser: ...}")
	}
	app.Resolver("auth", a.findUser)
	app.Resolver("auth", needUser)
	app.OnOpenAPI(describe)
	return nil
}

// ---- resolvers

type credentials struct {
	Token string `http:"header=Authorization" cli:"flag=authorization" mcp:"header=Authorization"`
}

// findUser gives *User. It is nil if nobody has signed in.
func (a *Auth[S]) findUser(ctx context.Context, in credentials) (*User, gowuwu.NoErrors) {
	if u, ok := ctx.Value(userKey{}).(User); ok {
		return &u, nil
	}
	if in.Token == "" {
		return nil, nil
	}
	u, err := a.cfg.FindUser(ctx, in.Token)
	if err != nil {
		return nil, err
	}
	return &u, nil
}

type maybeSignedIn struct {
	User *User `ext:"auth"`
}

// needUser gives User. It uses the resolver above, so the user is searched only once.
func needUser(_ context.Context, in maybeSignedIn) (User, gowuwu.Err[SignInFirst]) {
	if in.User == nil {
		return User{}, SignInFirst{}
	}
	return *in.User, nil
}

type userKey struct{}

// WithUser is for who has already verified the user, such as a bot, and for tests. Use it
// before Call.
func WithUser(ctx context.Context, u User) context.Context {
	return context.WithValue(ctx, userKey{}, u)
}

// ---- the chain

type signedIn struct {
	User User `ext:"auth"`
}

// WithAuth is for commands that need a login, but not the user.
func (a *Auth[S]) WithAuth() *S {
	return a.With(func(ctx context.Context, _ signedIn, next gowuwu.Next) gowuwu.NoErrors {
		return next(ctx)
	})
}

func (a *Auth[S]) WithRole(role string) *S {
	return a.With(func(ctx context.Context, in signedIn, next gowuwu.Next) gowuwu.Err[WrongRole] {
		if in.User.Role != role {
			return WrongRole{}
		}
		return next(ctx)
	})
}

// ---- a command. Who uses it chooses the channels.

func Me(_ context.Context, in signedIn) (User, gowuwu.NoErrors) { return in.User, nil }

// describe says in OpenAPI how to sign in. OpenAPI ignores Authorization as a parameter.
func describe(doc *openapi.Document) {
	used := false
	for _, methods := range doc.Paths {
		for _, op := range methods {
			i := slices.IndexFunc(op.Parameters, func(p openapi.Parameter) bool {
				return p.In == "header" && p.Name == "Authorization"
			})
			if i < 0 {
				continue
			}
			used = true
			op.Parameters = slices.Delete(op.Parameters, i, i+1)
			op.Security = []map[string][]string{{"auth": {}}}
			if op.Responses["401"] == nil { // it works without a login too
				op.Security = append(op.Security, map[string][]string{})
			}
		}
	}
	if used {
		doc.Components.SecuritySchemes = map[string]openapi.SecurityScheme{
			"auth": {Type: "apiKey", In: "header", Name: "Authorization"},
		}
	}
}
