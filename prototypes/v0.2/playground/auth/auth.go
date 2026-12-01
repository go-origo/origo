// Package auth adds .SignedIn(), c.Ext().MustUser() and the session commands. It imports no
// channel: the tags of Credentials are only text, and the app chooses where the commands go.
package auth

import (
	"context"
	"net/http"

	"github.com/gowuwu/gowuwu"
)

type User struct {
	Name  string
	Teams []string
}

type Config struct {
	FindUser func(ctx context.Context, token string) (User, error)
	Login    func(ctx context.Context, name, password string) (token string, err error)
}

// Credentials is the input of the SignedIn rule. Its field is protected: it comes only from
// these tags, never from a body, a query, a tool argument or a queue message.
type Credentials struct {
	Token string `http:"header=Authorization" cli:"flag=authorization" mcp:"header=Authorization"`
}

type SignInFirst struct {
	gowuwu.Unauthenticated[SignInFirst]
}

type WrongPassword struct {
	gowuwu.Unauthenticated[WrongPassword]
}

type Auth[S any] struct{ gowuwu.Ext[S] }

// SignedIn is a method of the chain: t.Add(todo.Create).Post("").SignedIn()
func (a *Auth[S]) SignedIn() *S {
	return a.Wrap(func(c *gowuwu.Ctx[Credentials], next gowuwu.Next) error {
		if _, err := user.Get(c); err == nil {
			return next(c) // WithUser or a rule above already knows who it is
		}
		if c.In.Token == "" {
			return SignInFirst{}
		}
		u, err := c.Config[Config]().FindUser(c, c.In.Token)
		if err != nil {
			return err // SignInFirst for a wrong token. Anything else, such as a lost database, is a 500
		}
		return next(user.With(c, u))
	}, SignInFirst{})
}

// MustUser is a method of c.Ext(). It works only after SignedIn or WithUser.
func (a Auth[S]) MustUser() User { return user.Must(a.Ctx()) }

// WithUser is for code that already knows the user, such as a bot or a test.
func WithUser(ctx context.Context, u User) context.Context { return user.With(ctx, u) }

var user = gowuwu.NewValue(func(*gowuwu.Call) (User, error) { return User{}, SignInFirst{} })

// Setup runs by itself, because Auth is in App.
func (*Auth[S]) Setup(a *gowuwu.App) {
	cfg := a.Config[Config]()
	if cfg.FindUser == nil {
		a.Fail("needs auth.Config{FindUser: ...}")
	}
	if cfg.Login != nil {
		a.Use(commands) // without Login, no session commands
	}
}

type Needs struct {
	gowuwu.Core[Needs]
	Auth[Needs]
}

type Ctx[In any] = gowuwu.AppCtx[Needs, In]

// SessionCommands are added here, but the app chooses their channels with Command.
type SessionCommands interface {
	SignIn(c *Ctx[Login]) (Token, gowuwu.Err[WrongPassword])
	Me(c *Ctx[gowuwu.NoInput]) (User, gowuwu.NoErrors)
	Logout(c *Ctx[gowuwu.NoInput]) (LoggedOut, gowuwu.NoErrors)
}

func commands(a *Needs) {
	var s SessionCommands = session{a.Config[Config]()}
	a.Add(s.SignIn).Doc("trade a name and a password for a token")
	a.Add(s.Me).SignedIn().Doc("who the token belongs to")
	a.Add(s.Logout).Doc("forget the session cookie")
}

type Login struct {
	Name     string `validate:"required"`
	Password string `validate:"required"`
}

type Token struct{ Token string }

type session struct{ cfg Config }

func (s session) SignIn(c *Ctx[Login]) (Token, gowuwu.Err[WrongPassword]) {
	token, err := s.cfg.Login(c, c.In.Name, c.In.Password)
	return Token{token}, err
}

func (s session) Me(c *Ctx[gowuwu.NoInput]) (User, gowuwu.NoErrors) {
	return c.Ext().MustUser(), nil
}

type LoggedOut struct {
	Session http.Cookie `http:"header=Set-Cookie"` // the CLI never prints it
}

func (s session) Logout(c *Ctx[gowuwu.NoInput]) (LoggedOut, gowuwu.NoErrors) {
	return LoggedOut{Session: http.Cookie{Name: "session", Value: "SECRET", MaxAge: -1}}, nil
}
