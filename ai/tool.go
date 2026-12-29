package ai

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

// Tool is something an agent can do. Make it with Function.
type Tool struct{ f *function }

type function struct {
	name, description string
	bind              func(*core.App) *core.Info
}

// command is a function bound to an app.
type command struct {
	cmd  *core.Info
	spec ToolSpec
}

var (
	functionsMu sync.Mutex
	functions   []*function
)

// Function makes a tool of f, a function with the signature of a command. Declare it in a
// package-level variable, next to the agent that uses it: every app of the program checks it
// when it starts, as it does its commands, and a run fails with a tool made later.
//
// The model picks tools by name and description, so describe when to use it. It fills the
// input fields that a caller of Call would, and never the ext ones, such as the user: those
// come from the ctx of the run. Validation runs, and the model reads the public errors of f.
//
// Calling f from an agent goes through no route. The middleware of a Branch, and options of a
// route such as web.MaxBody, do not run, so check who may do what in f itself or in its ext
// fields.
func Function[I, O any, L core.Failures](name, description string, f func(context.Context, I) (O, core.Result[L])) Tool {
	t := &function{name: name, description: strings.TrimSpace(description), bind: func(app *core.App) *core.Info {
		return app.Doc(core.Doc{Summary: description}).Command(f).Info()
	}}
	functionsMu.Lock()
	defer functionsMu.Unlock()
	functions = append(functions, t)
	return Tool{t}
}

func validName(name string) bool {
	return name != "" && len(name) <= 64 &&
		strings.Trim(name, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-") == ""
}

// setup binds the functions of the program to app.
func setup(app *core.App, st *state) error {
	functionsMu.Lock()
	defer functionsMu.Unlock()
	st.built = app.Built(channel.Key{})
	st.tools = make(map[*function]*command, len(functions))
	var errs []error
	for _, f := range functions {
		c := &command{cmd: f.bind(app), spec: ToolSpec{Name: f.name, Description: f.description}}
		if !validName(f.name) {
			errs = append(errs, fmt.Errorf("%s: ai.Function: the name %q must have 1 to 64 letters, digits, _ and -", c.cmd.Func, f.name))
		}
		if f.description == "" {
			errs = append(errs, fmt.Errorf("%s: ai.Function: %q needs a description, by which the model picks it", c.cmd.Func, f.name))
		}
		st.tools[f] = c
	}
	return errors.Join(errs...)
}

// describe returns the ToolSpec of c. Its fields are known only after Build.
func (st *state) describe(c *command) ToolSpec {
	view, _ := c.cmd.For("")
	var fields []core.Field
	for _, f := range view.Fields {
		if f.Normal("") {
			fields = append(fields, f)
		}
	}
	schemas := st.built.Schemas("#/$defs/")
	spec := c.spec
	spec.Schema = schemas.Object(fields)
	spec.Schema.Defs = schemas.Named()
	return spec
}

// call runs the function and returns what the model reads.
func (c *command) call(ctx context.Context, input []byte) (content string, isError bool) {
	out, err := c.cmd.CallJSON(channel.Key{}, ctx, input, nil, nil)
	if err != nil {
		return c.cmd.Public(channel.Key{}, ctx, err).Error(), true
	}
	output := c.cmd.Output()
	if output.Result == nil {
		return "done", false
	}
	data, err := channel.MarshalJSON(output.Of(out))
	if err != nil {
		c.cmd.ReportFailure(channel.Key{}, ctx, "", "ai: the output of a tool can't be JSON", err)
		return core.Internal.Message, true
	}
	return string(data), false
}
