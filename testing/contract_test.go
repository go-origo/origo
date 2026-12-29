package origotest_test

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/mcp"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
)

const secret = "dsn=postgres://admin:hunter2@db"

type signupInput struct {
	Email string `json:"email" validate:"required,email"`
	Name  string `json:"name" validate:"required,max=5"`
}

type contractHandles struct {
	undeclared *core.Command[getInput, todo]
	panics     *core.Command[getInput, todo]
	signup     *core.Command[signupInput, core.NoOutput]
}

func newContractClient(t *testing.T) (*origotest.Client, *contractHandles) {
	// These commands fail on purpose; their server-side logs are expected noise.
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	t.Cleanup(func() { slog.SetDefault(prev) })
	h := &contractHandles{}
	c := origotest.New(t, origo.Options[core.App]{
		Config: origo.Config{Channels: []core.Channel{web.New(web.Config{}), cli.New(cli.Config{}), mcp.New(mcp.Config{})}},
		Register: func(app *core.App) {
			h.undeclared = app.HTTP("POST /undeclared").CLI("undeclared").MCP("undeclared").Command(
				func(context.Context, getInput) (todo, core.NoErrors) {
					return todo{}, errors.New(secret)
				})
			h.panics = app.HTTP("POST /panics").CLI("panics").MCP("panics").Command(
				func(context.Context, getInput) (todo, core.NoErrors) {
					panic(secret)
				})
			h.signup = app.HTTP("POST /signup").CLI("signup").MCP("signup").Command(
				func(context.Context, signupInput) (core.NoOutput, core.NoErrors) {
					return core.NoOutput{}, nil
				})
		},
	})
	return c, h
}

// TestContractInternalErrorsStayPrivate checks that undeclared errors and
// panics reach every channel as the generic internal error, never with their
// message.
func TestContractInternalErrorsStayPrivate(t *testing.T) {
	c, h := newContractClient(t)
	for name, cmd := range map[string]*core.Command[getInput, todo]{
		"undeclared": h.undeclared,
		"panics":     h.panics,
	} {
		t.Run(name, func(t *testing.T) {
			origotest.Parity(t, c, cmd, getInput{ID: 1})
			for _, r := range []*origotest.Result{
				c.HTTP("POST /"+name, origotest.JSON(map[string]any{"id": 1})),
				c.CLI(name, "--id", "1"),
				c.MCP(name, map[string]any{"id": 1}),
			} {
				r.Category(core.CategoryInternal)
				leaked := string(r.Body) + string(r.Stderr) + r.Err.Message
				for _, v := range r.Headers {
					leaked += strings.Join(v, "")
				}
				if strings.Contains(leaked, "hunter2") {
					t.Errorf("%s leaked the internal error: %q", r.Channel, leaked)
				}
			}
		})
	}
}

// TestContractValidationFieldsMatch checks that every channel reports the same
// set of field errors for input that breaks several rules at once.
func TestContractValidationFieldsMatch(t *testing.T) {
	c, h := newContractClient(t)
	origotest.Parity(t, c, h.signup, signupInput{Email: "not-an-email", Name: "toolong"})
	origotest.Parity(t, c, h.signup, signupInput{})
}

// TestContractUnknownFieldsRejected checks that every channel fails closed on
// input the command does not declare.
func TestContractUnknownFieldsRejected(t *testing.T) {
	c, _ := newContractClient(t)
	valid := map[string]any{"email": "a@b.co", "name": "ada"}
	extra := map[string]any{"email": "a@b.co", "name": "ada", "admin": true}

	c.HTTP("POST /signup", origotest.JSON(valid)).OK()
	c.CLI("signup", "--email", "a@b.co", "--name", "ada").OK()
	c.MCP("signup", valid).OK()

	c.HTTP("POST /signup", origotest.JSON(extra)).Category(core.CategoryInvalid)
	c.CLI("signup", "--email", "a@b.co", "--name", "ada", "--admin").Category(core.CategoryInvalid)
	c.MCP("signup", extra).Category(core.CategoryInvalid)
}
