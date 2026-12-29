package origotest_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/mcp"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
)

type sometimesEdit struct {
	ID    int                    `json:"id"`
	Title core.Sometimes[string] `json:"title" validate:"required"`
	Done  core.Sometimes[bool]   `json:"done"`
}

type sometimesOut struct {
	Seen string `json:"seen"`
}

func TestParitySometimes(t *testing.T) {
	var cmd *core.Command[sometimesEdit, sometimesOut]
	c := origotest.New(t, origo.Options[core.App]{
		Config: origo.Config{Channels: []core.Channel{web.New(web.Config{}), cli.New(cli.Config{}), mcp.New(mcp.Config{})}},
		Register: func(a *core.App) {
			cmd = a.HTTP("PATCH /todos/{id}").CLI("edit").MCP("edit").Command(func(_ context.Context, in sometimesEdit) (sometimesOut, core.NoErrors) {
				s := "title:"
				if v, ok := in.Title.Get(); ok {
					s += v
				} else {
					s += "absent"
				}
				if v, ok := in.Done.Get(); ok && v {
					s += " done"
				}
				return sometimesOut{Seen: s}, nil
			})
		},
	})
	t.Run("absent", func(t *testing.T) { origotest.Parity(t, c, cmd, sometimesEdit{ID: 1}) })
	t.Run("present", func(t *testing.T) {
		origotest.Parity(t, c, cmd, sometimesEdit{ID: 1, Title: core.Some("Milk"), Done: core.Some(true)})
	})
}

type sometimesDetails struct {
	ID    int                    `json:"id"`
	Title core.Sometimes[string] `json:"title" validate:"required"`
}

type sometimesNested struct {
	Details sometimesDetails `json:"details"`
}

func TestParityNestedSometimesStaysAbsent(t *testing.T) {
	var cmd *core.Command[sometimesNested, sometimesOut]
	c := origotest.New(t, origo.Options[core.App]{
		Config: origo.Config{Channels: []core.Channel{web.New(web.Config{}), cli.New(cli.Config{}), mcp.New(mcp.Config{})}},
		Register: func(a *core.App) {
			cmd = a.HTTP("POST /details").CLI("details").MCP("details").Command(func(_ context.Context, in sometimesNested) (sometimesOut, core.NoErrors) {
				_, present := in.Details.Title.Get()
				return sometimesOut{Seen: fmt.Sprint("title present: ", present)}, nil
			})
		},
	})
	origotest.Parity(t, c, cmd, sometimesNested{Details: sometimesDetails{ID: 1}})
	origotest.Parity(t, c, cmd, sometimesNested{Details: sometimesDetails{ID: 1, Title: core.Some("Milk")}})
}
