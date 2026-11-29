package session

import (
	"context"
	"slices"

	"github.com/gowuwu/gowuwu"
)

const Cookie = "session"

type Customer struct {
	ID    string   `json:"id"`
	Name  string   `json:"name"`
	Email string   `json:"email"`
	Roles []string `json:"-"`
}

var (
	ErrSignIn    = gowuwu.Unauthenticated("sign in first")
	ErrForbidden = gowuwu.Forbidden("you are not allowed to do this")
)

type Config struct {
	Find func(ctx context.Context, token string) (Customer, error)
}

type Sessions[S any] struct{ gowuwu.Ext[S] }

func (s *Sessions[S]) SignedIn() *S        { return s.Set(signedIn{}) }
func (s *Sessions[S]) Role(name string) *S { return s.Set(role(name)) }

func (s Sessions[S]) Customer() Customer { return current.Must(s.Ctx()) }

func Current(ctx context.Context) Customer { return current.Must(ctx) }

type signedIn struct{}

type role string

var current = gowuwu.NewValue(func(c *gowuwu.Call) (Customer, error) {
	token := c.Cookie(Cookie)
	if token == "" {
		return Customer{}, ErrSignIn
	}
	cfg, _ := c.Find[Config]()
	return cfg.Find(c, token)
})

func (*Sessions[S]) Extend(g *gowuwu.Group) {
	cfg, _ := g.Config[Config]()
	if cfg.Find == nil {
		g.Fail("needs session.Config{Find: ...}")
		return
	}
	g.Set(cfg)
	g.Each(func(cmd *gowuwu.Command) error {
		_, signed := cmd.Find[signedIn]()
		need, guarded := cmd.Find[role]()
		if !signed && !guarded {
			return nil
		}
		cmd.Cookies = append(cmd.Cookies, Cookie)
		cmd.Errors = append(cmd.Errors, ErrSignIn)
		if guarded {
			cmd.Errors = append(cmd.Errors, ErrForbidden)
		}
		cmd.Wrap(func(c *gowuwu.Call, next gowuwu.Next) error {
			customer := current.Must(c)
			if guarded && !slices.Contains(customer.Roles, string(need)) {
				return ErrForbidden
			}
			return next(c)
		})
		return nil
	})
}
