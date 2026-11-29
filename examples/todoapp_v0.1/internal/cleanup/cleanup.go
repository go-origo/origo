package cleanup

import (
	"context"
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

type Service struct {
	days  int
	store Store
}

func New(cfg Config) *Service {
	days := cfg.Days
	if days <= 0 {
		days = 90
	}
	return &Service{days: days, store: cfg.Store}
}

func (s *Service) Purge(c *app.Ctx[app.NoInput]) (Result, error) {
	before := time.Now().AddDate(0, 0, -s.days)
	n, err := s.store.PurgeClosed(c, before)
	if err != nil {
		return Result{}, err
	}
	c.Log().Info("purged closed todos", "removed", n, "before", before)
	return Result{Removed: n}, nil
}
