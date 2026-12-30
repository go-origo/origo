package ai

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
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
	maxSteps := p.o.maxSteps
	if maxSteps < 1 {
		maxSteps = DefaultMaxSteps
	}
	rec, before, err := p.open(ctx)
	if err != nil {
		return nil, err
	}
	res := &Response[T]{Messages: slices.Concat(before, p.history, []Message{UserMessage(p.prompt)})}
	if err := rec.save(ctx, res.Messages, Usage{}); err != nil {
		return nil, err
	}
	if rec != nil {
		res.ConversationID = rec.id
		if err := emit(Event{Type: EventStart, ConversationID: rec.id}); err != nil {
			return res, err
		}
	}
	retried := false
	for {
		req.Messages = res.Messages
		step, err := st.step(ctx, req, emit)
		if err != nil {
			warnUnavailable(ctx, req, err)
			return res, err
		}
		calls := step.Message.Calls
		if step.Finish != FinishToolCalls {
			// The input of a call can be cut off too, and Native may hold the call.
			step.Message.Calls = nil
			if step.Finish != FinishStop || len(calls) > 0 {
				step.Message.Native, step.Message.NativeTo = nil, ""
			}
		}
		res.Steps++
		res.Usage.InputTokens += step.Usage.InputTokens
		res.Usage.OutputTokens += step.Usage.OutputTokens
		res.Text, res.Finish, res.Messages = step.Message.Text, step.Finish, append(res.Messages, step.Message)
		last := res.Steps == maxSteps
		if len(step.Message.Calls) > 0 {
			results := Message{Role: RoleTool}
			if last {
				err = fmt.Errorf("%w: agent %q did not answer in %d", ErrTooManySteps, p.o.agent, maxSteps)
			} else {
				results.Results, err = runTools(ctx, tools, calls, emit)
			}
			// Providers refuse a conversation with a call that has no result.
			for _, c := range calls[len(results.Results):] {
				results.Results = append(results.Results, Result{ID: c.ID, Name: c.Name, Content: "the run ended before this tool ran", IsError: true})
			}
			res.Messages = append(res.Messages, results)
			if err := rec.saveAfter(ctx, res.Messages, step.Usage, err); err != nil {
				return res, err
			}
			continue
		}
		if err := rec.save(ctx, res.Messages, step.Usage); err != nil {
			return res, err
		}
		if !structured {
			reflect.ValueOf(&res.Output).Elem().SetString(res.Text)
			return res, nil
		}
		if step.Finish != FinishStop {
			return res, fmt.Errorf("%w: the model stopped before the end: %s", ErrInvalidOutput, step.Finish)
		}
		var out T
		if err = channel.UnmarshalJSON([]byte(res.Text), &out); err == nil {
			err = st.built.CheckValue(channel.Key{}, &out)
			if _, invalid := errors.AsType[*core.Error](err); err != nil && !invalid {
				return res, err // a mistake in the tags of T, not in the answer
			}
		}
		if err == nil {
			res.Output = out
			return res, nil
		}
		if retried || last {
			return res, fmt.Errorf("%w: %w", ErrInvalidOutput, &hidden{err})
		}
		retried = true
		res.Messages = append(res.Messages, UserMessage("That answer does not fit the schema: "+err.Error()+"\nAnswer again."))
	}
}

// warnUnavailable logs err when clients see it as unavailable: core logs only internal errors,
// so nothing else tells of an outage. A caller that has left is not a failure of the provider.
func warnUnavailable(ctx context.Context, req Request, err error) {
	if errors.Is(err, publicUnavailable) && !errors.Is(ctx.Err(), context.Canceled) {
		slog.WarnContext(ctx, "ai request failed", "error", err, "agent", req.Agent, "model", req.Model)
	}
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

// runTools returns the results of the calls it started, also along with an error.
func runTools(ctx context.Context, tools map[string]*command, calls []Call, emit func(Event) error) ([]Result, error) {
	var results []Result
	for _, c := range calls {
		if err := ctx.Err(); err != nil {
			return results, err
		}
		if err := emit(Event{Type: EventToolCall, Call: &c}); err != nil {
			return results, err
		}
		r := Result{ID: c.ID, Name: c.Name}
		if t := tools[c.Name]; t != nil {
			r.Content, r.IsError = t.call(ctx, c.Input)
		} else {
			r.Content, r.IsError = "there is no tool with this name", true
		}
		err := ctx.Err()
		if err != nil && r.IsError { // what failed for a run that is over is no answer
			r.Content = "the run ended while this tool ran: it may have had its effect"
		}
		results = append(results, r)
		if err != nil {
			return results, err
		}
		if err := emit(Event{Type: EventToolResult, Result: &r}); err != nil {
			return results, err
		}
	}
	return results, nil
}
