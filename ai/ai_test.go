package ai_test

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"iter"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/ai"
	"github.com/go-origo/origo/ai/aitest"
	"github.com/go-origo/origo/core"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
)

type user struct{ Name string }

type userKey struct{}

type guest struct{ core.Unauthenticated[guest] }

func (guest) Error() string { return "log in" }

func currentUser(ctx context.Context, _ core.NoInput) (user, core.Err[guest]) {
	name, _ := ctx.Value(userKey{}).(string)
	if name == "" {
		return user{}, guest{}
	}
	return user{name}, nil
}

type orderInput struct {
	User user `ext:"auth"`
	ID   int  `json:"id" validate:"min=1"`
}

type order struct {
	ID    int    `json:"id"`
	Owner string `json:"owner"`
}

type orderNotFound struct{ core.NotFound[orderNotFound] }

func (orderNotFound) Error() string { return "no such order" }

type leaveKey struct{}

func getOrder(ctx context.Context, in orderInput) (order, core.Err[orderNotFound]) {
	if leave, ok := ctx.Value(leaveKey{}).(context.CancelFunc); ok {
		leave()
	}
	switch in.ID {
	case 404:
		return order{}, orderNotFound{}
	case 500:
		return order{}, errors.New("secret of the database")
	}
	return order{in.ID, in.User.Name}, nil
}

type question struct {
	Question string `json:"question"`
}

func askBilling(ctx context.Context, in question) (string, core.NoErrors) {
	res, err := billing.Prompt(in.Question).Run(ctx)
	if err != nil {
		return "", err
	}
	return res.Text, nil
}

type triage struct {
	Category string `json:"category" validate:"oneof=billing bug"`
	Priority int    `json:"priority" validate:"min=1,max=5"`
}

var (
	lookupOrder = ai.Function("lookup_order", "Find an order of the user.", getOrder)
	billing     = ai.Agent("billing").Tools(lookupOrder)
	support     = ai.Agent("support").Instructions("Help customers.").MaxSteps(4).
			Tools(lookupOrder, ai.Function("ask_billing", "Ask the billing expert.", askBilling))
)

type chatInput struct {
	Message string `json:"message" validate:"required"`
}

func chat(ctx context.Context, in chatInput) (string, core.NoErrors) {
	res, err := support.Prompt(in.Message).Run(ctx)
	if err != nil {
		return "", err
	}
	return res.Text, nil
}

func options() origo.Options[core.App] {
	return origo.Options[core.App]{
		Config: origo.Config{Channels: []core.Channel{web.New(web.Config{Middleware: []func(http.Handler) http.Handler{func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), userKey{}, r.Header.Get("X-User"))))
			})
		}}})}},
		Env: origo.NewEnv(nil),
		Register: func(a *core.App) {
			a.Resolver("auth", currentUser)
			a.HTTP("GET /orders/{id}").Command(getOrder)
			a.HTTP("POST /chat").Command(chat)
			a.HTTP("POST /stream").Stream(func(ctx context.Context, in chatInput, s *core.Stream[ai.Event]) core.NoErrors {
				_, err := support.Prompt(in.Message).StreamTo(ctx, s)
				return err
			})
			a.HTTP("POST /triage").Command(func(ctx context.Context, in chatInput) (triage, core.NoErrors) {
				res, err := ai.Prompt(in.Message).Output[triage]().Run(ctx)
				if err != nil {
					return triage{}, err
				}
				return res.Output, nil
			})
		},
	}
}

func setup(t *testing.T, replies ...aitest.Reply) (*origotest.Client, *aitest.Model) {
	opts, model := aitest.Isolate(options())
	model.Respond(replies...)
	return origotest.New(t, opts), model
}

func say(c *origotest.Client, path, message string) *origotest.Result {
	return c.HTTP("POST "+path, origotest.Header("X-User", "ana"), origotest.JSON(chatInput{message}))
}

// run calls f inside an app with a scripted model.
func run(t *testing.T, f func(ctx context.Context) error, replies ...aitest.Reply) (*aitest.Model, error) {
	t.Helper()
	opts, model := aitest.Isolate(options())
	model.Respond(replies...)
	routes := opts.Register
	var failed error
	opts.Register = func(a *core.App) {
		routes(a)
		a.HTTP("POST /run").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			failed = f(ctx)
			return core.NoOutput{}, nil
		})
	}
	origotest.New(t, opts).HTTP("POST /run", origotest.Header("X-User", "ana")).OK()
	return model, failed
}

func TestToolRunsAsTheUser(t *testing.T) {
	c, m := setup(t, aitest.Call("lookup_order", map[string]any{"id": 7}), aitest.Text("On its way."))
	say(c, "/chat", "Where is order 7?").OK()
	if r := m.Results(); len(r) != 1 || r[0].Content != `{"id":7,"owner":"ana"}` || r[0].IsError || r[0].ID != "call_1" {
		t.Errorf("results = %+v", r)
	}
	aitest.AssertPrompted(t, m, "support", "order 7")
	aitest.AssertToolCalled(t, m, "lookup_order")
	req := m.Requests()[0]
	if req.Instructions != "Help customers." || len(req.Tools) != 2 {
		t.Errorf("request = %+v", req)
	}
	if s := req.Tools[0].Schema; len(s.Properties) != 1 || *s.Properties["id"].Minimum != 1 {
		t.Errorf("the model must see id with its limit and no user: %+v", s)
	}
}

func TestToolErrorsGoToTheModel(t *testing.T) {
	for name, tt := range map[string]struct {
		tool  string
		input any
		want  string
	}{
		"validation":   {"lookup_order", map[string]any{"id": 0}, "must be at least 1"},
		"unknown":      {"lookup_order", map[string]any{"id": 7, "auth": "bob"}, `"auth"`},
		"type":         {"lookup_order", map[string]any{"id": "x"}, "/id"},
		"public error": {"lookup_order", map[string]any{"id": 404}, "no such order"},
		"internal":     {"lookup_order", map[string]any{"id": 500}, "internal error"},
		"no tool":      {"delete_order", map[string]any{"id": 7}, "no tool"},
	} {
		t.Run(name, func(t *testing.T) {
			c, m := setup(t, aitest.Call(tt.tool, tt.input), aitest.Text("Sorry."))
			say(c, "/chat", "hi").OK()
			r := m.Results()[0]
			if !r.IsError || !strings.Contains(r.Content, tt.want) || strings.Contains(r.Content, "secret") {
				t.Errorf("result = %+v, want an error with %q", r, tt.want)
			}
		})
	}
}

func TestModelCannotChooseTheUser(t *testing.T) {
	c, m := setup(t, aitest.Call("lookup_order", map[string]any{"id": 7, "User": map[string]any{"Name": "bob"}}), aitest.Text("Sorry."))
	say(c, "/chat", "hi").OK()
	if r := m.Results()[0]; strings.Contains(r.Content, "bob") {
		t.Errorf("result = %+v", r)
	}
	c, m = setup(t, aitest.Call("lookup_order", map[string]any{"id": 7}), aitest.Text("Log in."))
	c.HTTP("POST /chat", origotest.JSON(chatInput{"hi"})).OK() // a guest
	if r := m.Results()[0]; !r.IsError {
		t.Errorf("a guest got %+v", r)
	}
}

func TestBrokenInputStaysValidJSON(t *testing.T) {
	m, err := run(t, func(ctx context.Context) error {
		res, err := support.Prompt("hi").Run(ctx)
		if err != nil {
			return err
		}
		_, err = json.Marshal(res.Messages)
		return err
	}, aitest.Call("lookup_order", jsontext.Value(`{"id":`)), aitest.Text("Sorry."))
	if err != nil || !m.Results()[0].IsError || string(m.Requests()[1].Messages[1].Calls[0].Input) != `"{\"id\":"` {
		t.Errorf("err = %v, results = %+v", err, m.Results())
	}
}

func TestAgentAsATool(t *testing.T) {
	c, m := setup(t,
		aitest.Call("ask_billing", map[string]any{"question": "refund?"}).Call("lookup_order", map[string]any{"id": 7}),
		aitest.Text("No refund."), aitest.Text("Sorry."))
	say(c, "/chat", "hi").OK()
	if r := m.Results(); len(r) != 2 || r[0].Content != `"No refund."` || r[1].ID != "call_2" || r[1].IsError {
		t.Errorf("results = %+v", r)
	}
	aitest.AssertPrompted(t, m, "billing", "refund?")
}

func TestStream(t *testing.T) {
	c, _ := setup(t, aitest.Call("lookup_order", map[string]any{"id": 7}), aitest.Text("On its way."))
	body := string(say(c, "/stream", "hi").OK().Body)
	at := -1
	for _, want := range []string{`"type":"tool_call"`, `"type":"tool_result"`, `"delta":"On "`, `"delta":"its "`, `"delta":"way."`} {
		i := strings.Index(body, want)
		if i <= at {
			t.Fatalf("%s is missing or out of order in\n%s", want, body)
		}
		at = i
	}
}

func TestOutput(t *testing.T) {
	c, m := setup(t, aitest.Structured(triage{"billing", 9}), aitest.Structured(triage{"billing", 2}))
	say(c, "/triage", "hi").OK().JSONEq(triage{"billing", 2})
	reqs := m.Requests()
	if s := reqs[0].Output; s == nil || s.Type != "object" || s.Ref != "" || len(s.Properties) != 2 {
		t.Errorf("schema = %+v", s)
	}
	if last := reqs[1].Messages[2].Text; !strings.Contains(last, "priority: must be at most 5") {
		t.Errorf("the model was told %q", last)
	}

	// What the model got wrong is not the client's fault.
	c, _ = setup(t, aitest.Text("no JSON"), aitest.Structured(triage{"billing", 9}))
	if r := say(c, "/triage", "hi").Category(core.CategoryInternal); strings.Contains(string(r.Body), "priority") {
		t.Errorf("body = %s", r.Body)
	}
	_, err := run(t, func(ctx context.Context) error {
		_, err := ai.Prompt("hi").Output[triage]().Run(ctx)
		return err
	}, aitest.Text(`{"category":"bil`).Finish(ai.FinishLength))
	if !errors.Is(err, ai.ErrInvalidOutput) {
		t.Errorf("err = %v", err)
	}
	_, err = run(t, func(ctx context.Context) error {
		_, err := ai.Prompt("hi").Output[[]int]().Run(ctx)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "takes a struct") {
		t.Errorf("err = %v", err)
	}
}

func TestSteps(t *testing.T) {
	call := aitest.Call("lookup_order", map[string]any{"id": 7})
	m, err := run(t, func(ctx context.Context) error {
		_, err := support.Prompt("hi").Run(ctx)
		return err
	}, call, call, call, call, call)
	if !errors.Is(err, ai.ErrTooManySteps) || len(m.Requests()) != 4 {
		t.Errorf("err = %v after %d requests", err, len(m.Requests()))
	}
	// A call that was cut off must not run.
	m, err = run(t, func(ctx context.Context) error {
		res, err := support.Prompt("hi").Run(ctx)
		if err == nil && (res.Finish != ai.FinishLength || len(res.Messages) != 2 || res.Messages[1].Calls != nil) {
			t.Errorf("response = %+v", res)
		}
		return err
	}, call.Finish(ai.FinishLength))
	if err != nil || len(m.Requests()) != 1 {
		t.Errorf("err = %v after %d requests", err, len(m.Requests()))
	}
}

// A run that fails says which tools ran, in a conversation that a provider accepts.
func TestFailedRunKeepsItsRecord(t *testing.T) {
	call := aitest.Call("lookup_order", map[string]any{"id": 7})
	results := func(res *ai.Response[string]) []ai.Result {
		if res == nil || len(res.Messages) < 3 || len(res.Messages[1].Calls) != len(res.Messages[2].Results) {
			t.Fatalf("response = %+v", res)
		}
		return res.Messages[2].Results
	}
	_, _ = run(t, func(ctx context.Context) error {
		res, err := support.Prompt("hi").Run(ctx)
		if r := results(res); !errors.Is(err, ai.ErrProvider) || r[0].IsError || res.Steps != 1 {
			t.Errorf("results = %+v, %v", r, err)
		}
		return nil
	}, call, aitest.Fail(&ai.Error{Detail: "down"}))

	// No step is left to read the result: the tool must not run.
	_, _ = run(t, func(ctx context.Context) error {
		res, err := ai.Agent("once").Tools(lookupOrder).MaxSteps(1).Prompt("hi").Run(ctx)
		if r := results(res); !errors.Is(err, ai.ErrTooManySteps) || !r[0].IsError || !strings.Contains(r[0].Content, "before this tool ran") {
			t.Errorf("results = %+v, %v", r, err)
		}
		return nil
	}, call)

	// The caller leaves while the first of two tools runs.
	_, _ = run(t, func(ctx context.Context) error {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		res, err := support.Prompt("hi").Run(context.WithValue(ctx, leaveKey{}, cancel))
		if r := results(res); !errors.Is(err, context.Canceled) || r[0].IsError || !strings.Contains(r[1].Content, "before this tool ran") {
			t.Errorf("results = %+v, %v", r, err)
		}
		return nil
	}, call.Call("lookup_order", map[string]any{"id": 8}))
}

func TestOutputWithoutAStepLeft(t *testing.T) {
	_, err := run(t, func(ctx context.Context) error {
		_, err := ai.Agent("a").MaxSteps(1).Output[triage]().Prompt("hi").Run(ctx)
		return err
	}, aitest.Structured(triage{"billing", 9}))
	if !errors.Is(err, ai.ErrInvalidOutput) {
		t.Errorf("err = %v", err)
	}
	type badTag struct {
		A int `json:"a" validate:"nope"`
	}
	m, err := run(t, func(ctx context.Context) error {
		_, err := ai.Prompt("hi").Output[badTag]().Run(ctx)
		return err
	}, aitest.Text(`{"a":1}`), aitest.Text(`{"a":1}`))
	if err == nil || errors.Is(err, ai.ErrInvalidOutput) || !strings.Contains(err.Error(), "nope") || len(m.Requests()) > 1 {
		t.Errorf("err = %v after %d requests", err, len(m.Requests()))
	}
}

// A call that does not run must not stay in what goes back to the provider.
func TestCallsOfAStoppedAnswer(t *testing.T) {
	native := &nativeProvider{}
	o := options()
	o.Configure = func(cfg *origo.Config, _ *origo.Env) { origo.Section[ai.Config](cfg).Provider = native }
	routes := o.Register
	o.Register = func(a *core.App) {
		routes(a)
		a.HTTP("POST /run").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			res, err := ai.Prompt("hi").Run(ctx)
			if err != nil || res.Messages[1].Calls != nil || res.Messages[1].Native != nil || res.Text != "Done." {
				t.Errorf("response = %+v, %v", res, err)
			}
			return core.NoOutput{}, nil
		})
	}
	origotest.New(t, o).HTTP("POST /run").OK()
}

type nativeProvider struct{}

func (*nativeProvider) Generate(context.Context, ai.Request) iter.Seq2[ai.Chunk, error] {
	return func(yield func(ai.Chunk, error) bool) {
		yield(ai.Chunk{Done: &ai.Step{Finish: ai.FinishStop, Message: ai.Message{
			Text: "Done.", Calls: []ai.Call{{ID: "1", Name: "x"}}, Native: jsontext.Value(`[{"type":"tool_use"}]`), NativeTo: "x",
		}}}, nil)
	}
}

func TestOutageIsLogged(t *testing.T) {
	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(old)
	c, _ := setup(t, aitest.Fail(&ai.Error{Detail: "overloaded"}))
	say(c, "/chat", "hi").Category(core.CategoryUnavailable)
	if s := log.String(); strings.Count(s, "ai request failed") != 1 || !strings.Contains(s, "overloaded") || !strings.Contains(s, "agent=support") {
		t.Errorf("log = %s", s)
	}
}

func TestMessages(t *testing.T) {
	m, err := run(t, func(ctx context.Context) error {
		first, err := support.Prompt("one").Run(ctx)
		if err != nil {
			return err
		}
		data, err := json.Marshal(first.Messages)
		if err != nil {
			return err
		}
		var history []ai.Message
		if err := json.Unmarshal(data, &history); err != nil {
			return err
		}
		_, err = support.Prompt("two").Messages(history...).Run(ctx)
		return err
	}, aitest.Call("lookup_order", map[string]any{"id": 7}), aitest.Text("1"), aitest.Text("2"))
	if err != nil {
		t.Fatal(err)
	}
	last := m.Requests()[2].Messages
	if len(last) != 5 || last[2].Results[0].Content == "" || last[4].Text != "two" {
		t.Errorf("messages = %+v", last)
	}
}

func TestDefinitionIsImmutable(t *testing.T) {
	base := ai.Agent("a").Tools(lookupOrder)
	one, two := base.Tools(ai.Tool{}).Model("one"), base.Model("two")
	m, err := run(t, func(ctx context.Context) error {
		if _, err := one.Prompt("hi").Run(ctx); err == nil {
			t.Error("a zero Tool must fail the run")
		}
		_, err := two.Prompt("hi").Instructions("x").Run(ctx)
		return err
	}, aitest.Text("ok"))
	if err != nil {
		t.Fatal(err)
	}
	if r := m.Requests()[0]; r.Model != "two" || len(r.Tools) != 1 || r.Instructions != "x" {
		t.Errorf("request = %+v", r)
	}
}

func TestProviderErrors(t *testing.T) {
	c, _ := setup(t, aitest.Fail(&ai.Error{Kind: ai.ErrRateLimited, Detail: "slow down"}))
	say(c, "/chat", "hi").Category(core.CategoryUnavailable).Code("ai_unavailable")
	c, _ = setup(t, aitest.Fail(&ai.Error{Kind: ai.ErrUnauthorized, Detail: "bad key"}))
	say(c, "/chat", "hi").Category(core.CategoryInternal)

	e := &ai.Error{Kind: ai.ErrRateLimited}
	if e.RetryAfter() != time.Minute || e.Permanent() || !errors.Is(e, ai.ErrProvider) {
		t.Errorf("RetryAfter = %v, Permanent = %v", e.RetryAfter(), e.Permanent())
	}
	if !(&ai.Error{Kind: ai.ErrRejected}).Permanent() {
		t.Error("a rejected request fails again")
	}
}

func TestCanceledRunStops(t *testing.T) {
	m, err := run(t, func(ctx context.Context) error {
		ctx, cancel := context.WithCancel(ctx)
		cancel()
		_, err := support.Prompt("hi").Run(ctx)
		return err
	}, aitest.Text("ok"))
	if !errors.Is(err, context.Canceled) || len(m.Requests()) != 0 {
		t.Errorf("err = %v", err)
	}
}

func TestConfig(t *testing.T) {
	for name, tt := range map[string]struct {
		env  map[string]string
		want string
	}{
		"nothing":        {nil, ""},
		"unknown driver": {map[string]string{"AI_DRIVER": "claude", "AI_URL": "x"}, "available: anthropic"},
		"url alone":      {map[string]string{"AI_URL": "anthropic://secret-key@default"}, "AI_DRIVER is not"},
		"no url":         {map[string]string{"AI_DRIVER": "anthropic"}, "AI_URL: must be anthropic://KEY@default"},
		"bad url":        {map[string]string{"AI_DRIVER": "anthropic", "AI_URL": "secret-key"}, "AI_URL: must be"},
		"good":           {map[string]string{"AI_DRIVER": "anthropic", "AI_URL": "anthropic://secret-key@default"}, ""},
		"timeout":        {map[string]string{"AI_TIMEOUT": "-1s"}, "AI_TIMEOUT"},
	} {
		t.Run(name, func(t *testing.T) {
			o := options()
			o.Env = origo.NewEnv(tt.env)
			app, err := origo.New(o)
			if err == nil {
				err = errors.Join(app.Close(t.Context()))
			}
			switch {
			case tt.want == "" && err != nil:
				t.Error(err)
			case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want) || strings.Contains(err.Error(), "secret-key")):
				t.Errorf("err = %v, want %q", err, tt.want)
			}
		})
	}
	say(origotest.New(t, options()), "/chat", "hi").Category(core.CategoryInternal)
}

func TestMessageKeepsNative(t *testing.T) {
	in := ai.Message{Role: ai.RoleAssistant, Native: jsontext.Value(`[{"a":1}]`), NativeTo: "x"}
	data, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var out ai.Message
	if err := json.Unmarshal(data, &out); err != nil || !slices.Equal(out.Native, in.Native) {
		t.Errorf("%s: %+v, %v", data, out, err)
	}
}

type account struct{ id string }

func (a account) AuthIdentifier() string { return a.id }

func TestConversationMisuse(t *testing.T) {
	ana := ai.OwnerFor("ana")
	for name, tt := range map[string]struct {
		p    ai.Pending[string]
		want string
	}{
		"nil owner":     {support.Prompt("hi").Conversation("", nil), "no owner"},
		"nil user":      {support.Prompt("hi").Conversation("", (*account)(nil)), "no owner"},
		"unsaved user":  {support.Prompt("hi").Conversation("", ai.OwnerFor(0)), "no owner"},
		"empty ID":      {support.Prompt("hi").Conversation("", account{}), "no owner"},
		"only a title":  {support.Prompt("hi").ConversationTitle("Orders"), "need Conversation"},
		"only metadata": {support.Prompt("hi").Meta("a", 1), "need Conversation"},
		"bad metadata":  {support.Prompt("hi").Conversation("", ana).Meta("a", func() {}), "encode the Meta"},
		"no database":   {support.Prompt("hi").Conversation("", ana), "DATABASE_URL"},
	} {
		t.Run(name, func(t *testing.T) {
			m, err := run(t, func(ctx context.Context) error {
				_, err := tt.p.Run(ctx)
				return err
			})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want %q", err, tt.want)
			}
			aitest.AssertNothingPrompted(t, m)
		})
	}
}
