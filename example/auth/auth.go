// Package auth is an example of an external extension. It adds .WithAuth(), .WithRole() and
// .Public(), and the values ext:"auth" of type User and OptionalUser. It imports no channel.
package auth

import (
	"context"
	"errors"
	"reflect"
	"slices"

	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/openapi"
)

type User struct {
	Name string `json:"name"`
	Role string `json:"role"`
}

// OptionalUser is for commands that work with or without a login. Unlike *User, it can't be
// confused with User by a missing or extra *.
type OptionalUser struct {
	user User
	ok   bool
}

// Some wraps a user as an OptionalUser, for example in unit tests.
func Some(u User) OptionalUser { return OptionalUser{user: u, ok: true} }

// User returns the signed-in user, if any.
func (u OptionalUser) User() (User, bool) { return u.user, u.ok }

// SignedIn reports whether a user is present.
func (u OptionalUser) SignedIn() bool { return u.ok }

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
	app.OnBuild(checkAuth)
	app.OnOpenAPI(describe)
	return nil
}

// ---- resolvers

type credentials struct {
	Token string `http:"header=Authorization" cli:"flag=authorization" mcp:"header=Authorization"`
}

// findUser gives OptionalUser. Its zero value means nobody has signed in.
func (a *Auth[S]) findUser(ctx context.Context, in credentials) (OptionalUser, gowuwu.NoErrors) {
	if u, ok := ctx.Value(userKey{}).(User); ok {
		return Some(u), nil
	}
	if in.Token == "" {
		return OptionalUser{}, nil
	}
	u, err := a.cfg.FindUser(ctx, in.Token)
	if err != nil {
		return OptionalUser{}, err
	}
	return Some(u), nil
}

type maybeSignedIn struct {
	User OptionalUser `ext:"auth"`
}

// needUser gives User. It uses the resolver above, so the user is searched only once.
func needUser(_ context.Context, in maybeSignedIn) (User, gowuwu.Err[SignInFirst]) {
	u, ok := in.User.User()
	if !ok {
		return User{}, SignInFirst{}
	}
	return u, nil
}

type userKey struct{}
type publicKey struct{}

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

// Public marks a command or branch as intentionally accessible without a login.
func (a *Auth[S]) Public() *S { return a.Set(publicKey{}, true) }

// checkAuth makes auth fail-closed: every command must require a login, accept OptionalUser,
// or be explicitly marked .Public().
func checkAuth(cmd *gowuwu.Info) error {
	needsUser := cmd.UsesExt("auth", reflect.TypeFor[User]())
	optional := cmd.UsesExt("auth", reflect.TypeFor[OptionalUser]())
	_, isPublic := cmd.Value(publicKey{})
	switch {
	case isPublic && needsUser:
		return errors.New("auth: marked .Public(), but still requires login")
	case !isPublic && !needsUser && !optional:
		return errors.New("auth: missing login check: use auth.User, auth.OptionalUser, .WithAuth(), or mark .Public()")
	}
	return nil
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
