// Package aitest scripts the model of an app in tests:
//
//	opts, model := aitest.Isolate(bootstrap.Options())
//	c := origotest.New(t, opts)
//	model.Respond(
//		aitest.Call("lookup_order", map[string]any{"id": 7}),
//		aitest.Text("It is on its way."),
//	)
//	c.HTTP("POST /chat", origotest.JSON(in)).OK()
//	aitest.AssertToolCalled(t, model, "lookup_order")
//
// Tools really run, with their validation and the user of the request. No request leaves the
// test, and a prompt without a reply left fails.
package aitest

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/ai"
	"github.com/go-origo/origo/internal/channel"
)

// Reply is what the model answers to one step.
type Reply struct {
	step ai.Step
	err  error
}

// Text replies with s.
func Text(s string) Reply {
	return Reply{step: ai.Step{Message: ai.Message{Text: s}, Finish: ai.FinishStop}}
}

// Structured replies with v as JSON, for an agent with Output.
func Structured(v any) Reply {
	data, err := channel.MarshalJSON(v)
	if err != nil {
		return Fail(fmt.Errorf("aitest: Structured: %w", err))
	}
	return Text(string(data))
}

// Call replies with a call of a tool. input is encoded as JSON; a jsontext.Value is sent as it
// is, valid or not.
func Call(tool string, input any) Reply { return Reply{}.Call(tool, input) }

// Call adds another call to r, which the model asks for in the same step.
func (r Reply) Call(tool string, input any) Reply {
	data, raw := input.(jsontext.Value)
	var err error
	if !raw {
		data, err = channel.MarshalJSON(input)
	}
	if err != nil {
		return Fail(fmt.Errorf("aitest: Call: %w", err))
	}
	r.step.Finish = ai.FinishToolCalls
	r.step.Message.Calls = append(slices.Clip(r.step.Message.Calls), ai.Call{
		ID: fmt.Sprintf("call_%d", len(r.step.Message.Calls)+1), Name: tool, Input: data,
	})
	return r
}

// Finish replies as r, stopped for another reason, such as ai.FinishLength.
func (r Reply) Finish(f ai.Finish) Reply {
	r.step.Finish = f
	return r
}

// Fail makes a step fail with err, such as an *ai.Error.
func Fail(err error) Reply { return Reply{err: err} }

// Model is a scripted ai.Provider that records what it is asked.
type Model struct {
	mu       sync.Mutex
	replies  []Reply
	requests []ai.Request
}

// Isolate replaces the model of the app after its configuration runs.
func Isolate[S any](o origo.Options[S]) (origo.Options[S], *Model) {
	m := &Model{}
	configure := o.Configure
	o.Configure = func(cfg *origo.Config, env *origo.Env) {
		if configure != nil {
			configure(cfg, env)
		}
		origo.Section[ai.Config](cfg).Provider = m
	}
	return o, m
}

// Respond queues replies, one for each step.
func (m *Model) Respond(replies ...Reply) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.replies = append(m.replies, replies...)
}

// Requests returns the steps asked so far.
func (m *Model) Requests() []ai.Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.requests)
}

// Results returns the results of all tools so far, in order.
func (m *Model) Results() []ai.Result {
	var results []ai.Result
	for _, r := range m.Requests() {
		results = append(results, r.Messages[len(r.Messages)-1].Results...)
	}
	return results
}

// Generate implements ai.Provider. The text comes word by word.
func (m *Model) Generate(ctx context.Context, req ai.Request) iter.Seq2[ai.Chunk, error] {
	return func(yield func(ai.Chunk, error) bool) {
		if err := ctx.Err(); err != nil {
			yield(ai.Chunk{}, err)
			return
		}
		m.mu.Lock()
		m.requests = append(m.requests, req)
		reply := Fail(errors.New("aitest: the model has no reply left: add one with Respond"))
		if len(m.replies) > 0 {
			reply, m.replies = m.replies[0], m.replies[1:]
		}
		m.mu.Unlock()
		if reply.err != nil {
			yield(ai.Chunk{}, reply.err)
			return
		}
		for word := range strings.SplitAfterSeq(reply.step.Message.Text, " ") {
			if word != "" && !yield(ai.Chunk{Text: word}, nil) {
				return
			}
		}
		yield(ai.Chunk{Done: &reply.step}, nil)
	}
}

// AssertPrompted fails t unless a step of agent, "" for a Prompt, had text in its messages.
func AssertPrompted(t testing.TB, m *Model, agent, text string) {
	t.Helper()
	for _, r := range m.Requests() {
		if r.Agent == agent && slices.ContainsFunc(r.Messages, func(msg ai.Message) bool { return strings.Contains(msg.Text, text) }) {
			return
		}
	}
	t.Errorf("aitest: agent %q was not prompted with %q", agent, text)
}

// AssertNothingPrompted fails t if the model was asked anything.
func AssertNothingPrompted(t testing.TB, m *Model) {
	t.Helper()
	if n := len(m.Requests()); n > 0 {
		t.Errorf("aitest: the model was asked %d times, want none", n)
	}
}

// AssertToolCalled fails t unless a tool ran and answered without an error.
func AssertToolCalled(t testing.TB, m *Model, tool string) {
	t.Helper()
	for _, r := range m.Results() {
		if r.Name == tool && !r.IsError {
			return
		}
	}
	t.Errorf("aitest: tool %q did not run without an error; results: %+v", tool, m.Results())
}
