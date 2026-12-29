package origotest_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/mcp"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
)

var (
	errCorrupt = errors.New("the archive is corrupt")
	errSearch  = errors.New("search is offline")
)

func reportOptions(hook func(context.Context, error)) origo.Options[core.App] {
	return origo.Options[core.App]{
		Env:    origo.NewEnv(nil),
		Config: origo.Config{Channels: []core.Channel{web.New(web.Config{}), cli.New(cli.Config{}), mcp.New(mcp.Config{})}, Errors: origo.Errors{Report: hook}},
		Register: func(a *core.App) {
			a.HTTP("POST /import").CLI("import").MCP("import").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
				return core.NoOutput{}, fmt.Errorf("import: %w", errCorrupt)
			})
			a.HTTP("POST /orders").CLI("orders").MCP("orders").Command(func(ctx context.Context, _ struct {
				Title string `json:"title" validate:"required"`
			}) (core.NoOutput, core.NoErrors) {
				origo.Report(ctx, fmt.Errorf("refresh search: %w", errSearch))
				return core.NoOutput{}, nil
			})
			a.HTTP("POST /crash").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) { panic("boom") })
		},
	}
}

func TestReported(t *testing.T) {
	var hook int
	c := origotest.New(t, reportOptions(func(context.Context, error) { hook++ }))
	bad, good := map[string]any{}, map[string]any{"title": "x"}

	c.HTTP("POST /import").Status(500).Reported(errCorrupt)
	c.HTTP("POST /orders", origotest.JSON(bad)).Status(400).NothingReported()
	c.HTTP("POST /orders", origotest.JSON(good)).OK().Reported(errSearch)
	c.CLI("import").Reported(errCorrupt)
	c.CLI("orders").NothingReported()
	c.MCP("import", nil).Reported(errCorrupt)
	c.MCP("orders", good).OK().Reported(errSearch)
	if p := origotest.ReportedAs[*core.PanicError](t, c.HTTP("POST /crash").Status(500)); p.Value != "boom" || !strings.Contains(p.Stack, "reported_test.go") {
		t.Errorf("reported %#v", p)
	}
	if hook != 6 {
		t.Errorf("the hook of the app ran %d times, want 6", hook)
	}
}

func TestReportedFailures(t *testing.T) {
	spy := &spyTB{TB: t}
	c := origotest.New(spy, reportOptions(nil))
	for want, check := range map[string]func(){
		`http: the call reported no errors, want the archive is corrupt among them`: func() {
			c.HTTP("POST /orders").Reported(errCorrupt)
		},
		`import: the archive is corrupt", want none`: func() { c.HTTP("POST /import").NothingReported() },
		`want a *core.PanicError`:                    func() { origotest.ReportedAs[*core.PanicError](spy, c.HTTP("POST /import")) },
	} {
		spy.errs = nil
		if check(); len(spy.errs) != 1 || !strings.Contains(spy.errs[0], want) {
			t.Errorf("failures = %q, want %q", spy.errs, want)
		}
	}
}
