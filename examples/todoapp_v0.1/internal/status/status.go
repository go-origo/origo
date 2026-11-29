package status

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/gowuwu/gowuwu/app"
)

type Module struct {
	version string
	started atomic.Int64
}

func New(version string) *Module {
	return &Module{version: version}
}

func (m *Module) Setup(s *app.Server) error {
	if m.version == "" {
		return errors.New("status: version is required")
	}
	s.HandleHTTP("GET /status", m.serve)
	return nil
}

func (m *Module) Start(ctx context.Context) error {
	m.started.Store(time.Now().UTC().Unix())
	return nil
}

func (m *Module) Stop(ctx context.Context) error {
	m.started.Store(0)
	return nil
}

func (m *Module) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"version": m.version,
		"started": m.started.Load(),
	})
}
