package ai

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

func (p Pending[T]) run(ctx context.Context, emit func(Event) error) (*Response[T], error) {
	st, err := module.From(ctx)
	if err != nil {
		return nil, err
	}
	req, tools, err := st.request(p.o)
	if err != nil {
		return nil, err
	}
	typ := reflect.TypeFor[T]()
	structured := typ.Kind() != reflect.String
	if structured {
		if req.Output, err = st.outputSchema(typ); err != nil {
			return nil, err
		}
	}
	req.Messages = append(slices.Clone(p.history), UserMessage(p.prompt))
	maxSteps := p.o.maxSteps
	if maxSteps < 1 {
		maxSteps = DefaultMaxSteps
	}
	res := &Response[T]{}
	retried := false
	for range maxSteps {
		step, err := st.step(ctx, req, emit)
		if err != nil {
			return nil, err
		}
		if step.Finish != FinishToolCalls {
			// The input of a call can be cut off too.
			step.Message.Calls = nil
			if step.Finish != FinishStop {
				step.Message.Native, step.Message.NativeTo = nil, ""
			}
		}
		req.Messages = append(req.Messages, step.Message)
		res.Steps++
		res.Usage.InputTokens += step.Usage.InputTokens
		res.Usage.OutputTokens += step.Usage.OutputTokens
		res.Text, res.Finish, res.Messages = step.Message.Text, step.Finish, req.Messages
		if len(step.Message.Calls) > 0 {
			results, err := runTools(ctx, tools, step.Message.Calls, emit)
			if err != nil {
				return nil, err
			}
			req.Messages = append(req.Messages, results)
			continue
		}
		if !structured {
			reflect.ValueOf(&res.Output).Elem().SetString(res.Text)
			return res, nil
		}
		if step.Finish != FinishStop {
			return nil, fmt.Errorf("%w: the model stopped before the end: %s", ErrInvalidOutput, step.Finish)
		}
		var out T
		if err = st.decode(res.Text, &out); err == nil {
			res.Output = out
			return res, nil
		}
		if retried {
			return nil, fmt.Errorf("%w: %w", ErrInvalidOutput, &hidden{err})
		}
		retried = true
		req.Messages = append(req.Messages, UserMessage("That answer does not fit the schema: "+err.Error()+"\nAnswer again."))
	}
	return nil, fmt.Errorf("%w: agent %q did not answer in %d", ErrTooManySteps, p.o.agent, maxSteps)
}

// hidden keeps clients from seeing the validation errors of an Output as those of their own
// input.
type hidden struct{ err error }

func (h *hidden) Error() string { return h.err.Error() }

func (st *state) request(o options) (Request, map[string]*command, error) {
	req := Request{Agent: o.agent, Model: o.model, Instructions: o.instructions, MaxOutputTokens: o.maxOutputTokens}
	if st.provider == nil {
		return req, nil, ErrNotConfigured
	}
	if req.Model == "" {
		req.Model = st.model
	}
	tools := make(map[string]*command, len(o.tools))
	for _, t := range o.tools {
		if t.f == nil {
			return req, nil, toolError(o.agent, "", "make it with ai.Function")
		}
		c := st.tools[t.f]
		if c == nil {
			return req, nil, toolError(o.agent, t.f.name, "it was made after the app started: declare it in a package-level variable")
		}
		if tools[t.f.name] != nil {
			return req, nil, toolError(o.agent, t.f.name, "two tools have this name")
		}
		tools[t.f.name] = c
		req.Tools = append(req.Tools, st.describe(c))
	}
	return req, tools, nil
}

// outputSchema returns the schema of t, whose root is an object and not a reference, as the
// providers require.
func (st *state) outputSchema(t reflect.Type) (*core.Schema, error) {
	if t.Kind() != reflect.Struct {
		return nil, fmt.Errorf("ai: Output takes a struct, not %v", t)
	}
	schemas := st.built.Schemas("#/$defs/")
	root := schemas.Type(t)
	defs := schemas.Named()
	if name, ok := strings.CutPrefix(root.Ref, "#/$defs/"); ok && defs[name] != nil {
		root = defs[name]
	}
	if root.Type != "object" {
		return nil, fmt.Errorf("ai: Output takes a struct that is a JSON object, and %v is not", t)
	}
	o := *root
	if len(defs) > 0 {
		o.Defs = defs
	}
	return &o, nil
}

// decode reads the answer of the model into out, a pointer to a struct.
func (st *state) decode(text string, out any) error {
	if err := channel.UnmarshalJSON([]byte(text), out); err != nil {
		return err
	}
	return st.built.CheckValue(channel.Key{}, out)
}

// step asks the model once.
func (st *state) step(ctx context.Context, req Request, emit func(Event) error) (*Step, error) {
	ctx, cancel := context.WithTimeout(ctx, st.timeout)
	defer cancel()
	// A provider may keep the request, and the next step appends to the messages.
	req.Messages = slices.Clone(req.Messages)
	for chunk, err := range st.provider.Generate(ctx, req) {
		if err != nil {
			return nil, err
		}
		if chunk.Text != "" {
			if err := emit(Event{Type: EventTextDelta, Delta: chunk.Text}); err != nil {
				return nil, err
			}
		}
		if chunk.Done != nil {
			step := *chunk.Done
			step.Message.Role = RoleAssistant
			step.Message.Calls = slices.Clone(step.Message.Calls)
			for i, c := range step.Message.Calls {
				if len(c.Input) == 0 {
					step.Message.Calls[i].Input = []byte("{}")
				} else if !c.Input.IsValid() { // it would break the JSON of the message
					quoted, err := channel.MarshalJSON(strings.ToValidUTF8(string(c.Input), "\uFFFD"))
					if err != nil {
						return nil, err
					}
					step.Message.Calls[i].Input = quoted
				}
			}
			return &step, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, &Error{Detail: "the answer of the provider ended early", Err: errors.New("no end of the step")}
}

func runTools(ctx context.Context, tools map[string]*command, calls []Call, emit func(Event) error) (Message, error) {
	m := Message{Role: RoleTool}
	for _, c := range calls {
		if err := ctx.Err(); err != nil {
			return m, err
		}
		if err := emit(Event{Type: EventToolCall, Call: &c}); err != nil {
			return m, err
		}
		r := Result{ID: c.ID, Name: c.Name}
		if t := tools[c.Name]; t != nil {
			r.Content, r.IsError = t.call(ctx, c.Input)
		} else {
			r.Content, r.IsError = "there is no tool with this name", true
		}
		// What failed for a run that is over is no answer to the model.
		if err := ctx.Err(); err != nil {
			return m, err
		}
		if err := emit(Event{Type: EventToolResult, Result: &r}); err != nil {
			return m, err
		}
		m.Results = append(m.Results, r)
	}
	return m, nil
}
