package auth

import (
	"net/http"
	"time"

	"example.com/bank/app"
	"example.com/bank/session"
	"example.com/bank/store"
	"github.com/gowuwu/gowuwu"
)

var (
	ErrBadCredentials  = gowuwu.Unauthenticated("wrong email or password")
	ErrTooManyAttempts = gowuwu.Limited("too many attempts, try again later")
)

type TooManyAttempts struct {
	RetryAfter int `json:"retry_after"`
}

func (TooManyAttempts) Error() string { return ErrTooManyAttempts.Error() }
func (TooManyAttempts) Unwrap() error { return ErrTooManyAttempts }

type Credentials struct {
	Email    string `validate:"required,email"`
	Password string `validate:"required" secret:"true"`
}

func (Credentials) Errors() []error { return []error{ErrBadCredentials, TooManyAttempts{}} }

type LoginOut struct {
	Session http.Cookie `header:"Set-Cookie"`
	Body    session.Customer
}

type LogoutIn struct {
	Token string `cookie:"session"`
}

type LogoutOut struct {
	Session http.Cookie `header:"Set-Cookie"`
}

type Auth struct{ db *store.DB }

func New(db *store.DB) *Auth { return &Auth{db: db} }

func (a *Auth) Login(c *app.Ctx[Credentials]) (LoginOut, error) {
	if wait := a.db.LoginBackoff(c, c.In.Email); wait > 0 {
		return LoginOut{}, TooManyAttempts{RetryAfter: int(wait.Seconds())}
	}
	customer, err := a.db.CheckPassword(c, c.In.Email, c.In.Password)
	if err != nil {
		return LoginOut{}, err
	}
	token, err := a.db.NewSession(c, customer.ID, 24*time.Hour)
	if err != nil {
		return LoginOut{}, err
	}
	return LoginOut{
		Session: http.Cookie{
			Name:     session.Cookie,
			Value:    token,
			MaxAge:   int((24 * time.Hour).Seconds()),
			HttpOnly: true,
			Secure:   true,
			SameSite: http.SameSiteLaxMode,
		},
		Body: customer,
	}, nil
}

func (a *Auth) Logout(c *app.Ctx[LogoutIn]) (LogoutOut, error) {
	if err := a.db.EndSession(c, c.In.Token); err != nil {
		return LogoutOut{}, err
	}
	return LogoutOut{Session: http.Cookie{Name: session.Cookie, MaxAge: -1}}, nil
}

func (a *Auth) Me(c *app.Ctx[gowuwu.NoInput]) (session.Customer, error) {
	return c.Ext().Customer(), nil
}
