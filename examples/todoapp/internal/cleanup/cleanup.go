package cleanup

import (
	"context"
	"errors"
	"time"

	"github.com/gowuwu/gowuwu/app"
)

type Store interface {
	PurgeClosed(ctx context.Context, before time.Time) (int, error)
}

type Config struct {
	Days  int
	Store Store
}

type Result struct {
	Removed int `json:"removed"`
}

type Module struct{ cfg Config }

func New(cfg Config) *Module {
	if cfg.Days == 0 {
		cfg.Days = 90
	}
	return &Module{cfg: cfg}
}

func (m *Module) Setup(s *app.Server) error {
	if m.cfg.Store == nil {
		return errors.New("cleanup: Store is required")
	}
	if m.cfg.Days < 0 {
		return errors.New("cleanup: Days must be >= 0")
	}
	return nil
}

func (m *Module) Purge(c *app.Ctx[app.NoInput]) (Result, error) {
	before := time.Now().AddDate(0, 0, -m.cfg.Days)
	n, err := m.cfg.Store.PurgeClosed(c, before)
	if err != nil {
		return Result{}, err
	}
	c.Log().Info("purged closed todos", "removed", n, "before", before)
	return Result{Removed: n}, nil
}
