package shop

import (
	"bytes"
	"context"
	"example.com/auth"
	"log/slog"
	"strings"
	"testing"

	"example.com/audit"
	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/web"
	"shop/app"
)

type clock interface{ Now() string }
type fixed struct{}

func (fixed) Now() string { return "12" }

func TestInterfaceValue(t *testing.T) {
	v := gowuwu.NewValue(func(*gowuwu.Call) (clock, error) { return nil, nil })
	read := func(c *gowuwu.Ctx[none]) (struct{ clock }, error) {
		x, err := v.Get(c)
		return struct{ clock }{x}, err
	}
	x, err := gowuwu.Test(v.With(t.Context(), fixed{}), read, nil)
	if err != nil || x.Now() != "12" {
		t.Error(x, err)
	}
	x, err = gowuwu.Test(t.Context(), read, nil)
	if err != nil || x.clock != nil {
		t.Error(x, err)
	}
}

// What happens with a := c.Ext() and a chain method.
func TestKeptApp(t *testing.T) {
	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(old)
	a := gowuwu.NewApp[app.App](auth.Config{FindUser: find})
	a.Add(func(c *app.Ctx[none]) (string, error) { x := c.Ext(); x.Status(201); return "", nil }).Get("/").Name("x")
	h, err := a.Handler()
	if err != nil {
		t.Fatal(err)
	}
	code, _ := get(h, "GET", "/", "")
	line, _, _ := strings.Cut(log.String(), `\n`)
	t.Log(code, line)
	if code != 500 {
		t.Error(code)
	}
}

func TestRetry(t *testing.T) {
	n := 0
	v := gowuwu.NewValue(func(*gowuwu.Call) (int, error) { n++; return 0, context.DeadlineExceeded })
	x := web.New()
	tries := 0
	x.Wrap(func(c *gowuwu.Call, next gowuwu.Next) error { _ = next(c); tries++; return next(c) })
	x.Add(func(c *gowuwu.Ctx[none]) (string, error) { _, err := v.Get(c); return "", err }).Get("/").Name("x")
	h, _ := x.Handler()
	get(h, "GET", "/", "")
	t.Log("retry: value computed", n, "time(s)")
}

func bench(b *testing.B, reg func(*app.App)) {
	a := gowuwu.NewApp[app.App](auth.Config{FindUser: find})
	reg(a)
	if _, err := a.Handler(); err != nil {
		b.Fatal(err)
	}
	cmd := a.Commands()[0]
	b.ReportAllocs()
	for b.Loop() {
		if err := cmd.Run(b.Context(), gowuwu.Request{Channel: "http", Meta: func(string) string { return "it" }, Read: func(gowuwu.Field) (gowuwu.Raw, bool, error) { return gowuwu.Raw{}, false, nil }}, func(any) error { return nil }); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkPlainNoValues(b *testing.B) {
	bench(b, func(a *app.App) {
		a.Add(func(c *gowuwu.Ctx[none]) (string, error) { return "", nil }).Get("/").Name("x")
	})
}
func BenchmarkAppNoValues(b *testing.B) {
	bench(b, func(a *app.App) { a.Add(func(c *app.Ctx[none]) (string, error) { return "", nil }).Get("/").Name("x") })
}
func BenchmarkAppThreeValues(b *testing.B) {
	bench(b, func(a *app.App) {
		a.Add(func(c *app.Ctx[none]) (string, error) {
			_, err := c.Ext().User()
			c.Ext().Zone()
			return c.Ext().Lang(), err
		}).Get("/").Name("x")
	})
}

// Contexts made by hand.
func TestBareCtx(t *testing.T) {
	_, err := audit.Label.Get(&gowuwu.Ctx[none]{})
	t.Log(err)
	if err == nil {
		t.Error("silent")
	}
	defer func() { t.Log(recover()) }()
	(&app.Ctx[none]{}).Ext().Lang()
}
