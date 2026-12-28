// Package auth is an example extension adding fail-closed authentication,
// .WithAuth(), .WithRole(), .Public(), and ext:"auth" resolvers for User and OptionalUser.
package auth

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/openapi"
)

// User represents an authenticated user resolved from request credentials or context.
type User struct {
	Name string `json:"name"`
	Role string `json:"role"`
}

// OptionalUser represents an optional authenticated user for commands that behave
// differently for signed-in vs anonymous callers.
type OptionalUser struct {
	user User
	ok   bool
}

// Some wraps a User as an OptionalUser (useful in unit tests and resolvers).
func Some(u User) OptionalUser { return OptionalUser{user: u, ok: true} }

// User returns the signed-in user and whether one is present.
func (u OptionalUser) User() (User, bool) { return u.user, u.ok }

// SignedIn reports whether a user is present.
func (u OptionalUser) SignedIn() bool { return u.ok }

// Config configures user lookup for the auth extension. The app sets it in its
// bootstrap, never by building the extension:
//
//	Configure: func(cfg *origo.Config, _ *origo.Env) {
//		origo.Section[auth.Config](cfg).FindUser = config.FindUser
//	},
type Config struct {
	// FindUser returns InvalidToken for a credential it rejects, which callers see as 401.
	// Any other error stays private and callers see 500.
	FindUser func(ctx context.Context, token string) (User, error)
}

type (
	// SignInFirst is returned when authentication is required but absent.
	SignInFirst struct {
		core.Unauthenticated[SignInFirst]
	}
	// InvalidToken is returned when FindUser rejects the credentials.
	InvalidToken struct {
		core.Unauthenticated[InvalidToken]
	}
	// WrongRole is returned when the authenticated user lacks the required role.
	WrongRole struct{ core.Forbidden[WrongRole] }
)

// module holds Config for every app. An app that does not embed Auth, such as one
// that only uses User, needs no FindUser; one that does fails to build without it.
var module = origo.Register(origo.Module[Config, Config]{
	Name:  "auth",
	Start: func(cfg Config) (Config, error) { return cfg, nil },
})

// Auth is the authentication extension embedded in App. Its zero value is ready:
// FindUser comes from Config.
type Auth[S any] struct {
	core.Ext[S]
}

// Setup registers auth resolvers, fail-closed build checks, and OpenAPI security hooks.
func (a *Auth[S]) Setup(app *core.App) error {
	cfg, err := module.Of(app)
	if err != nil {
		return err
	}
	if cfg.FindUser == nil {
		return errors.New("needs origo.Section[auth.Config](cfg).FindUser in the bootstrap")
	}
	app.Resolver("auth", findUser(cfg.FindUser))
	app.Resolver("auth", needUser)
	// "get /v1/todos" → anonymous allowed; web leaves Authorization out of the parameters.
	secured := map[string]bool{}
	app.OnBuild(func(cmd *core.Info) error {
		required := cmd.UsesExt("auth", reflect.TypeFor[User]())
		if required || cmd.UsesExt("auth", reflect.TypeFor[OptionalUser]()) {
			secured[strings.ToLower(cmd.Method("http"))+" "+cmd.Address("http")] = !required
		}
		return checkAuth(cmd)
	})
	app.OnOpenAPI(func(doc *openapi.Document) { describe(doc, secured) })
	return nil
}

type credentials struct {
	Token string `http:"header=Authorization" cli:"flag=authorization" mcp:"header=Authorization" ws:"header=Authorization"`
}

func findUser(find func(context.Context, string) (User, error)) func(context.Context, credentials) (OptionalUser, core.Err[InvalidToken]) {
	return func(ctx context.Context, in credentials) (OptionalUser, core.Err[InvalidToken]) {
		if u, ok := ctx.Value(userKey{}).(User); ok {
			return Some(u), nil
		}
		if in.Token == "" {
			return OptionalUser{}, nil
		}
		u, err := find(ctx, in.Token)
		if err != nil {
			return OptionalUser{}, err
		}
		return Some(u), nil
	}
}

type maybeSignedIn struct {
	User OptionalUser `ext:"auth"`
}

func needUser(_ context.Context, in maybeSignedIn) (User, core.Err[SignInFirst]) {
	u, ok := in.User.User()
	if !ok {
		return User{}, SignInFirst{}
	}
	return u, nil
}

type (
	userKey   struct{}
	publicKey struct{}
)

// WithUser attaches a pre-verified User to ctx before Command.Call.
func WithUser(ctx context.Context, u User) context.Context {
	return context.WithValue(ctx, userKey{}, u)
}

type signedIn struct {
	User User `ext:"auth"`
}

// WithAuth requires a signed-in user without passing User to the command input.
func (a *Auth[S]) WithAuth() *S {
	return a.With(func(ctx context.Context, _ signedIn, next core.Next) core.NoErrors {
		return next(ctx)
	})
}

// WithRole requires a signed-in user having the given role.
func (a *Auth[S]) WithRole(role string) *S {
	return a.With(func(ctx context.Context, in signedIn, next core.Next) core.Err[WrongRole] {
		if in.User.Role != role {
			return WrongRole{}
		}
		return next(ctx)
	})
}

// Public marks a command or branch as intentionally accessible without authentication.
func (a *Auth[S]) Public() *S { return a.Set(publicKey{}, true) }

// checkAuth refuses a command that clients reach and that does not say who may call it.
// Jobs, schedules and CLI commands run on the server, and modules bind some of their own.
func checkAuth(cmd *core.Info) error {
	needsUser := cmd.UsesExt("auth", reflect.TypeFor[User]())
	optional := cmd.UsesExt("auth", reflect.TypeFor[OptionalUser]())
	_, isPublic := cmd.Value(publicKey{})
	switch {
	case isPublic && needsUser:
		return errors.New("auth: marked .Public(), but still requires login")
	case !isPublic && !needsUser && !optional && clientsReach(cmd):
		return errors.New("auth: missing login check: use auth.User, auth.OptionalUser, .WithAuth(), or mark .Public()")
	}
	return nil
}

func clientsReach(cmd *core.Info) bool {
	return slices.ContainsFunc([]string{"http", "ws", "mcp", "grpc"}, func(channel string) bool {
		_, ok := cmd.For(channel)
		return ok
	})
}

// Me returns the currently authenticated user.
func Me(_ context.Context, in signedIn) (User, core.NoErrors) { return in.User, nil }

func describe(doc *openapi.Document, secured map[string]bool) {
	used := false
	for path, methods := range doc.Paths {
		for method, op := range methods {
			anonymous, ok := secured[method+" "+path]
			if !ok {
				continue
			}
			used = true
			op.Security = []map[string][]string{{"auth": {}}}
			if anonymous {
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
