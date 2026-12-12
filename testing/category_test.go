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

type outOfCredit struct {
	core.Custom[outOfCredit]
}

func (outOfCredit) Category() core.CategorySpec {
	return core.CategorySpec{Name: "payment_required", Base: core.CategoryForbidden, HTTP: 402, Exit: 10}
}

type payIn struct {
	Amount int `json:"amount"`
}

func TestParityCustomCategory(t *testing.T) {
	var cmd *core.Command[payIn, core.NoOutput]
	c := origotest.New(t, origo.Options[core.App]{
		Config: origo.Config{HTTP: &web.Config{}, CLI: &cli.Config{}, MCP: &mcp.Config{}},
		Routes: func(a *core.App) {
			cmd = a.HTTP("POST /pay").CLI("pay").MCP("pay").Command(func(context.Context, payIn) (core.NoOutput, core.Err[outOfCredit]) {
				return core.NoOutput{}, outOfCredit{}
			})
		},
	})
	origotest.Parity(t, c, cmd, payIn{Amount: 5})
	c.HTTP("POST /pay", origotest.JSON(payIn{Amount: 5})).Status(402).Category("payment_required").Code("out_of_credit")
	c.CLI("pay", "--amount", "5").Status(10).Category("payment_required")
}
