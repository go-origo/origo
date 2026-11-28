package cachectl

import (
	"errors"

	"github.com/gowuwu/gowuwu/app"
	"github.com/gowuwu/gowuwu/channel"
)

type Config struct{ MaxAge int }

type Module struct {
	cfg     Config
	Headers *app.Plugin
}

func New(cfg Config) *Module {
	m := &Module{cfg: cfg}
	m.Headers = &app.Plugin{Name: "cachectl", Channels: []channel.Kind{channel.HTTP}, Around: m.around}
	return m
}

func (m *Module) Setup(s *app.Server) error {
	if m.cfg.MaxAge < 0 {
		return errors.New("cachectl: MaxAge must be >= 0")
	}
	s.Use(m.Headers)
	return nil
}

func (m *Module) around(c *app.Context, next func(*app.Context) error) error {
	return next(c)
}
