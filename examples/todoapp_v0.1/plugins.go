package main

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"strings"
	"time"

	"github.com/gowuwu/gowuwu/app"
)

var session = &app.Plugin{
	Name: "session",
	Provide: app.Provide(func(c *app.Context) (User, error) {
		var token string
		if r := c.Request(); r != nil {
			var ok bool
			token, ok = strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			if !ok {
				return User{}, ErrUnauthenticated
			}
		} else {
			token = os.Getenv("TODOAPP_TOKEN")
		}
		if u, ok := verify(token); ok {
			return u, nil
		}
		return User{}, ErrUnauthenticated
	}),
	Doc: app.Doc{Errors: []error{ErrUnauthenticated}},
}

func orgOf(db *DB) *app.Plugin {
	return &app.Plugin{
		Name: "org",
		Provide: app.Provide(func(c *app.Context, u User) (Org, error) {
			o, ok := db.Org(c, u.Org)
			if !ok {
				return Org{}, ErrUnauthenticated
			}
			return o, nil
		}),
		Guard: app.Guard(func(c *app.Context, o Org) error {
			if o.Suspended {
				return ErrOrgSuspended
			}
			return nil
		}),
		Doc: app.Doc{Errors: []error{ErrUnauthenticated, ErrOrgSuspended}},
	}
}

var reqid = &app.Plugin{
	Name: "reqid",
	Provide: app.ProvideNamed("id", func(c *app.Context) (string, error) {
		id := ""
		if r := c.Request(); r != nil {
			id = r.Header.Get("X-Request-Id")
		}
		if id == "" {
			b := make([]byte, 8)
			rand.Read(b)
			id = hex.EncodeToString(b)
		}
		c.WithLogger(c.Log().With("req_id", id))
		if h := c.ResponseHeader(); h != nil {
			h.Set("X-Request-Id", id)
		}
		return id, nil
	}),
}

var slowlog = &app.Plugin{
	Name: "slowlog",
	Around: func(c *app.Context, next func(*app.Context) error) error {
		start := time.Now()
		err := next(c)
		if d := time.Since(start); d > 500*time.Millisecond {
			c.Log().Warn("slow op", "op", c.Op().Name, "channel", c.Channel(), "took", d, "err", err)
		}
		return err
	},
}
