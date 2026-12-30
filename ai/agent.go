package ai

import (
	"context"
	"slices"

	"github.com/go-origo/origo/core"
)

// DefaultMaxSteps is how many times a run asks the model at most, unless MaxSteps says
// otherwise.
const DefaultMaxSteps = 10

// Definition is an agent that answers with a T: a string, or the struct given to Output. It
// is immutable: every method returns a new copy.
type Definition[T any] struct{ o options }

type options struct {
	agent, instructions, model string
	tools                      []Tool
	maxSteps, maxOutputTokens  int
	maxMessages                int
}

// Agent starts the definition of an agent. The name appears in errors and tests.
func Agent(name string) Definition[string] { return Definition[string]{options{agent: name}} }

// Instructions sets the system prompt.
func (d Definition[T]) Instructions(text string) Definition[T] {
	d.o.instructions = text
	return d
}

// Model sets the model, by the name its provider gives it. The default is AI_MODEL.
func (d Definition[T]) Model(name string) Definition[T] {
	d.o.model = name
	return d
}

// Tools adds what the agent can do.
func (d Definition[T]) Tools(tools ...Tool) Definition[T] {
	d.o.tools = slices.Concat(d.o.tools, tools)
	return d
}

// MaxSteps limits how many times a run asks the model: once for the answer, and once more
// after each round of tools. Tools that the model asks for in the last step do not run. Values
// below 1 select DefaultMaxSteps.
func (d Definition[T]) MaxSteps(n int) Definition[T] {
	d.o.maxSteps = n
	return d
}

// MaxOutputTokens limits what the model writes in each step, its reasoning included.
func (d Definition[T]) MaxOutputTokens(n int) Definition[T] {
	d.o.maxOutputTokens = n
	return d
}

// Output makes the agent answer with an O, a struct, which its validate tags describe to the
// model and then check.
func (d Definition[T]) Output[O any]() Definition[O] { return Definition[O](d) }

// Prompt starts a run of the agent.
func (d Definition[T]) Prompt(text string) Pending[T] {
	return Pending[T]{o: d.o, prompt: text}
}

// Pending is a run that has not started. It is immutable: every method returns a new copy.
type Pending[T any] struct {
	o       options
	history []Message
	prompt  string
	conv    conversation
}

// Prompt starts a run without an agent.
func Prompt(text string) Pending[string] { return Pending[string]{prompt: text} }

// Instructions sets the system prompt, in place of the agent's.
func (p Pending[T]) Instructions(text string) Pending[T] {
	p.o.instructions = text
	return p
}

// Model sets the model, in place of the agent's.
func (p Pending[T]) Model(name string) Pending[T] {
	p.o.model = name
	return p
}

// Output makes the run answer with an O, as Definition.Output does.
func (p Pending[T]) Output[O any]() Pending[O] { return Pending[O](p) }

// Messages adds what was said before the prompt, such as Response.Messages of the last run.
// Conversation does this from the database. Store them on the server: a client that sends its own can put words in the mouth of the
// model and of the tools. Go on with the same Instructions and Tools, and put what changes, such
// as the date, in the prompt: the reasoning of some models is only valid after the ones it was
// written for, and is dropped otherwise.
func (p Pending[T]) Messages(history ...Message) Pending[T] {
	p.history = slices.Concat(p.history, history)
	return p
}

// Response is a run, which is not finished when it comes with an error.
type Response[T any] struct {
	// Output is the answer: Text or, after Output, the struct.
	Output T
	// Text is what the model wrote in the last step.
	Text string
	// Messages is the whole conversation: the history, the prompt, the tools and the answer.
	// Of a saved one, it has only what the model got.
	Messages []Message
	// ConversationID is that of the saved conversation, after Pending.Conversation.
	ConversationID string
	// Finish says whether the answer is complete: FinishStop, FinishLength or FinishRefusal. It
	// is FinishToolCalls, or empty, only along with an error.
	Finish Finish
	// Usage is the sum of all Steps.
	Usage Usage
	// Steps is how many times the model was asked.
	Steps int
}

// The types of an Event.
const (
	// EventStart is sent first in a saved conversation, with its ID in ConversationID.
	EventStart = "stream_start"
	// EventTextDelta is a piece of the text, in Delta.
	EventTextDelta = "text_delta"
	// EventToolCall is a tool about to run, in Call.
	EventToolCall = "tool_call"
	// EventToolResult is what it answered, in Result.
	EventToolResult = "tool_result"
)

// Event is something that happens in a run, for StreamTo.
type Event struct {
	Type           string  `json:"type"`
	ConversationID string  `json:"conversation_id,omitzero"`
	Delta          string  `json:"delta,omitzero"`
	Call           *Call   `json:"call,omitzero"`
	Result         *Result `json:"result,omitzero"`
}

// Run runs the agent to the end of its answer. Tools run one at a time, in the order the model
// asks for them. An error of a tool goes to the model, not to the caller.
//
// A run that fails after it started returns its Response along with the error. Its tools may
// already have changed something: Messages says which ran, and can go on with another prompt.
// Running the same prompt again can run them twice.
func (p Pending[T]) Run(ctx context.Context) (*Response[T], error) {
	return p.run(ctx, func(Event) error { return nil })
}

// StreamTo is Run that also sends s each Event as it happens. Call it from a stream command:
//
//	func Chat(ctx context.Context, in ChatInput, s *core.Stream[ai.Event]) core.NoErrors {
//		_, err := agent.Prompt(in.Message).StreamTo(ctx, s)
//		return err
//	}
//
// The events hold the inputs and results of the tools, which the client then sees. When the
// client goes away, the request to the provider and the tools stop.
func (p Pending[T]) StreamTo(ctx context.Context, s *core.Stream[Event]) (*Response[T], error) {
	return p.run(ctx, s.Send)
}
