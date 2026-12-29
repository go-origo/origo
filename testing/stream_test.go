package origotest_test

import (
	"context"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/mcp"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
)

type tickIn struct {
	N    int  `json:"n"`
	Fail bool `json:"fail"`
}

type tick struct {
	Seq int `json:"seq"`
}

type tickGone struct{ core.NotFound[tickGone] }

func TestStreamParity(t *testing.T) {
	var cmd *core.StreamCommand[tickIn, tick]
	c := origotest.New(t, origo.Options[core.App]{
		Config: origo.Config{Channels: []core.Channel{web.New(web.Config{}), cli.New(cli.Config{}), mcp.New(mcp.Config{})}},
		Register: func(a *core.App) {
			cmd = a.HTTP("POST /ticks").CLI("ticks").MCP("ticks").Stream(func(_ context.Context, in tickIn, s *core.Stream[tick]) core.Err[tickGone] {
				for i := range in.N {
					if err := s.Send(tick{Seq: i}); err != nil {
						return err
					}
				}
				if in.Fail {
					return tickGone{}
				}
				return nil
			})
		},
	})
	for name, in := range map[string]tickIn{
		"empty":             {},
		"items":             {N: 3},
		"fail before items": {Fail: true},
		"fail after items":  {N: 2, Fail: true},
	} {
		t.Run(name, func(t *testing.T) { origotest.StreamParity(t, c, cmd, in) })
	}
}
