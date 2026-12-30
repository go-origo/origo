// Package ai runs prompts and agents on language models from origo apps, in the shape of the
// ai package of Laravel for Go.
//
//	res, err := ai.Prompt("Summarize this text: " + text).Run(ctx)
//	// res.Text
//
// An agent keeps its instructions and tools in one place, next to the commands that use it. A
// tool is a function with the signature of a command, whether or not a route exposes it too:
//
//	var lookupOrder = ai.Function("lookup_order", "Find an order of the user.", orders.Get)
//
//	var agent = ai.Agent("support").
//		Instructions("Help customers with their orders.").
//		Tools(lookupOrder)
//
//	func Chat(ctx context.Context, in ChatInput) (ChatOutput, core.NoErrors) {
//		res, err := agent.Prompt(in.Message).Run(ctx)
//		if err != nil {
//			return ChatOutput{}, err
//		}
//		return ChatOutput{Reply: res.Text}, nil
//	}
//
// The function runs as the user of ctx, with its ext fields, its validation and its declared
// errors. The model reads its result, or its public error, and goes on. See Function for
// what does not apply.
//
// Output makes the answer a struct, checked against its validate tags:
//
//	type Triage struct {
//		Category string `json:"category" validate:"oneof=billing bug other"`
//		Priority int    `json:"priority" validate:"min=1,max=5"`
//	}
//
//	res, err := ai.Prompt(ticket).Output[Triage]().Run(ctx)
//	// res.Output.Priority
//
// StreamTo sends the answer while the model writes it, from a stream command.
//
// # Conversations
//
// A run remembers nothing by default. Conversation keeps a chat in the app's database, for its
// user, and gives the model the last messages of it:
//
//	res, err := agent.Prompt(in.Message).Conversation(in.ConversationID, in.User).Run(ctx)
//	// res.ConversationID goes to the client, which sends it back with the next message
//
// Create the tables in a migration, with ai.CreateTables. Conversations(in.User) lists, reads
// and deletes the chats of a user, and PruneConversations the old ones of all.
//
// # Drivers
//
// Import the drivers in bootstrap once, and the environment switches between them:
//
//	import (
//		_ "github.com/go-origo/origo/ai/anthropic"
//		_ "github.com/go-origo/origo/ai/gemini"
//		_ "github.com/go-origo/origo/ai/openai"
//	)
//
// Claude:
//
//	AI_DRIVER=anthropic
//	AI_URL=anthropic://KEY@default
//	AI_MODEL=claude-opus-5-5
//
// OpenAI:
//
//	AI_DRIVER=openai
//	AI_URL=openai://KEY@default
//	AI_MODEL=gpt-6.2-sol
//
// Gemini:
//
//	AI_DRIVER=gemini
//	AI_URL=gemini://KEY@default
//	AI_MODEL=gemini-helium
//
// OpenCode, with the paid models of all of these and others behind one key:
//
//	AI_DRIVER=opencode
//	AI_URL=opencode://KEY@default
//	AI_MODEL=claude-sonnet-5-6
//
// Ollama, or another server with the Chat Completions API of OpenAI:
//
//	AI_DRIVER=openai-compatible
//	AI_URL=http://localhost:11434/v1
//	AI_MODEL=llama3.2
//
// There is no default driver: without AI_DRIVER an app starts, and each run fails with
// ErrNotConfigured.
//
// Tests script the model with origo/ai/aitest.
package ai

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"strings"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/drivers"
)

// DefaultTimeout caps each call to the model when Config.Timeout is zero.
const DefaultTimeout = 10 * time.Minute

// Provider talks to the models of one service. One that also implements io.Closer is closed
// with the app when a Driver opened it.
type Provider interface {
	// Generate asks the model for one step. It yields the text as it comes, then a Chunk
	// with Done as the last one, or an error, and stops the request when the loop ends. Its
	// errors never quote a credential; an *Error tells what went wrong.
	Generate(ctx context.Context, req Request) iter.Seq2[Chunk, error]
}

// Request is one step asked of a Provider.
type Request struct {
	// Agent is the name of the agent, or "" for a Prompt.
	Agent string
	// Model is the name the provider gives the model.
	Model string
	// Instructions is the system prompt.
	Instructions string
	Messages     []Message
	Tools        []ToolSpec
	// Output is the schema of the answer, an object, or nil for text.
	Output *core.Schema
	// MaxOutputTokens limits the answer. 0 leaves it to the provider.
	MaxOutputTokens int
}

// ToolSpec describes a tool to the model.
type ToolSpec struct {
	Name, Description string
	Schema            *core.Schema
}

// Chunk is a piece of a step: some Text or, at the end, Done.
type Chunk struct {
	Text string
	Done *Step
}

// Step is what the model answered to one Request.
type Step struct {
	Message Message
	Finish  Finish
	Usage   Usage
}

// Finish says why the model stopped.
type Finish string

const (
	// FinishStop is the end of the answer.
	FinishStop Finish = "stop"
	// FinishToolCalls waits for the results of tools.
	FinishToolCalls Finish = "tool_calls"
	// FinishLength cut the answer at the limit of tokens.
	FinishLength Finish = "length"
	// FinishRefusal is a model, or a filter of its provider, that declined to answer.
	FinishRefusal Finish = "refusal"
)

// Usage counts tokens. InputTokens includes the cached ones.
type Usage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

func (u Usage) plus(v Usage) Usage {
	return Usage{InputTokens: u.InputTokens + v.InputTokens, OutputTokens: u.OutputTokens + v.OutputTokens}
}

// Driver opens a Provider for a URL without connecting. Its errors must never quote url.
type Driver struct {
	Name string
	Open func(url string) (Provider, error)
	// Validate checks url without side effects, so that New, env:check and deploy:check
	// report a bad AI_URL before any Start. Nil only requires a non-empty url.
	Validate func(url string) error
}

// RegisterDriver adds d to the Config.Drivers of every app of the program, and returns d. A
// driver package calls it, so that importing the package is enough:
//
//	var Driver = ai.RegisterDriver(ai.Driver{...})
func RegisterDriver(d Driver) Driver {
	return drivers.Register(d, func(c *Config) *[]Driver { return &c.Drivers })
}

// Config is the ai module configuration. Override it in bootstrap with
// origo.Section[ai.Config](cfg).
type Config struct {
	// Driver selects one of Drivers (AI_DRIVER). Empty configures no model.
	Driver string
	// URL is the address and the key the driver uses (AI_URL), such as
	// anthropic://KEY@default. Errors never quote it.
	URL string
	// Model is the model of the agents and prompts that do not choose one (AI_MODEL).
	Model string
	// Timeout caps each call to the model when ctx has no shorter deadline (AI_TIMEOUT).
	// 0 selects DefaultTimeout.
	Timeout time.Duration
	// Drivers are the drivers that Driver can name: those of the imported packages, unless
	// the app sets others.
	Drivers []Driver
	// Provider replaces the driver with a custom one. Whoever sets it closes it.
	Provider Provider
}

var module = origo.Register(origo.Module[Config, *state]{
	Name:    "ai",
	Default: Config{Timeout: DefaultTimeout},
	Env: func(c *Config, env *origo.Env) {
		c.Driver = env.String("DRIVER", c.Driver)
		c.URL = env.String("URL", c.URL)
		c.Model = env.String("MODEL", c.Model)
		c.Timeout = env.Duration("TIMEOUT", c.Timeout)
	},
	Validate: validate,
	Start:    start,
	Setup:    setup,
	Stop: func(_ context.Context, st *state) error {
		if st.closer == nil {
			return nil
		}
		return st.closer.Close()
	},
	Uses:     Config.uses,
	Describe: func(st *state) string { return st.desc },
	Deploy: func(c Config) []string {
		if c.uses() == "" {
			return []string{"AI_DRIVER is not set: prompts and agents fail"}
		}
		return nil
	},
})

type state struct {
	provider Provider
	closer   io.Closer
	model    string
	desc     string
	timeout  time.Duration
	// Set by setup.
	built *core.Built
	tools map[*function]*command
}

func (c Config) uses() string {
	switch {
	case c.Provider != nil:
		return "custom"
	case c.Driver == "":
		return ""
	case c.Model == "":
		return c.Driver
	default:
		return c.Driver + ", " + c.Model
	}
}

func (c Config) driver() (Driver, error) {
	names := make([]string, len(c.Drivers))
	for i, d := range c.Drivers {
		if d.Name == c.Driver {
			if d.Open == nil {
				return Driver{}, fmt.Errorf("AI_DRIVER: driver %q has nil Open", d.Name)
			}
			return d, nil
		}
		names[i] = d.Name
	}
	available := "none"
	if len(names) > 0 {
		available = strings.Join(names, ", ")
	}
	return Driver{}, fmt.Errorf("AI_DRIVER is an unknown driver (available: %s); %s", available,
		drivers.Import("ai", strings.TrimSuffix(c.Driver, "-compatible"), "anthropic", "openai"))
}

func validate(c Config) error {
	var errs []error
	if c.Timeout < 0 {
		errs = append(errs, errors.New("AI_TIMEOUT must not be negative"))
	}
	switch {
	case c.Provider != nil:
	case c.Driver == "" && c.URL != "":
		errs = append(errs, errors.New("AI_URL is set but AI_DRIVER is not"))
	case c.Driver != "":
		d, err := c.driver()
		switch {
		case err != nil:
			errs = append(errs, err)
		case d.Validate != nil:
			if err := d.Validate(c.URL); err != nil {
				errs = append(errs, fmt.Errorf("AI_URL: %w", err))
			}
		case c.URL == "":
			errs = append(errs, fmt.Errorf("AI_URL is not set, and driver %q needs it", d.Name))
		}
	}
	return errors.Join(errs...)
}

func start(c Config) (*state, error) {
	st := &state{provider: c.Provider, model: c.Model, timeout: c.Timeout, desc: c.uses()}
	if st.timeout == 0 {
		st.timeout = DefaultTimeout
	}
	if st.provider != nil || c.Driver == "" {
		if st.desc == "" {
			st.desc = "not configured"
		}
		return st, nil
	}
	d, err := c.driver()
	if err != nil {
		return nil, err
	}
	if st.provider, err = d.Open(c.URL); err != nil {
		return nil, err
	}
	st.closer, _ = st.provider.(io.Closer)
	return st, nil
}
