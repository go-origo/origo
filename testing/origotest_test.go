package origotest_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/mcp"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
)

type (
	user struct {
		Name string `json:"name"`
	}
	tokenInput struct {
		Token string `http:"header=Authorization" cli:"flag=authorization" mcp:"header=Authorization"`
	}
	signInFirst struct {
		core.Unauthenticated[signInFirst]
	}
	titleTaken struct {
		core.Conflict[titleTaken]
		Name string `json:"name"`
	}
	noCredit struct {
		core.Forbidden[noCredit] `http:"status=402"`
	}
	notFound struct {
		core.NotFound[notFound]
	}
	tag struct {
		Key string `json:"key"`
	}
	createInput struct {
		Title string        `json:"title" validate:"required,max=50"`
		TTL   time.Duration `json:"ttl"`
		Meta  *tag          `json:"meta"`
		User  user          `ext:"auth"`
	}
	todo struct {
		ID    int           `json:"id"`
		Title string        `json:"title"`
		TTL   time.Duration `json:"ttl"`
		Meta  *tag          `json:"meta,omitzero"`
		By    string        `json:"by"`
	}
	createdTodo struct {
		Location string `http:"header=Location"`
		Status   int    `http:"status=201"`
		Todo     todo   `result:"*"`
	}
	getInput struct {
		ID int `json:"id" validate:"min=1"`
	}
	listInput struct {
		Query string `json:"q"`
	}
	listOutput struct {
		Items []todo `json:"items"`
	}
	cookieInput struct {
		Session string `http:"cookie=sid"`
	}
)

func (e titleTaken) Error() string { return fmt.Sprintf("%q is taken", e.Name) }

type todoStore struct {
	mu    sync.Mutex
	items []todo
}

func (s *todoStore) Create(_ context.Context, in createInput) (createdTodo, core.Err2[titleTaken, noCredit]) {
	if in.Title == "paid" {
		return createdTodo{}, noCredit{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, existing := range s.items {
		if existing.Title == in.Title {
			return createdTodo{}, titleTaken{Name: in.Title}
		}
	}
	t := todo{
		ID:    len(s.items) + 1,
		Title: in.Title,
		TTL:   in.TTL,
		Meta:  in.Meta,
		By:    in.User.Name,
	}
	s.items = append(s.items, t)
	return createdTodo{
		Location: fmt.Sprintf("/v1/todos/%d", t.ID),
		Todo:     t,
	}, nil
}

func (s *todoStore) Get(_ context.Context, in getInput) (todo, core.Err[notFound]) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.items {
		if t.ID == in.ID {
			return t, nil
		}
	}
	return todo{}, notFound{}
}

func (s *todoStore) List(_ context.Context, in listInput) (listOutput, core.NoErrors) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []todo
	for _, t := range s.items {
		if in.Query == "" || strings.Contains(t.Title, in.Query) {
			out = append(out, t)
		}
	}
	return listOutput{Items: out}, nil
}

func (s *todoStore) Clear(_ context.Context, _ struct {
	User user `ext:"auth"`
}) (core.NoOutput, core.NoErrors) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.items = nil
	return core.NoOutput{}, nil
}

type handles struct {
	create *core.Command[createInput, createdTodo]
	get    *core.Command[getInput, todo]
	list   *core.Command[listInput, listOutput]
	clear  *core.Command[struct {
		User user `ext:"auth"`
	}, core.NoOutput]
}

func newTestOptions(store *todoStore, h *handles) origo.Options[core.App] {
	return origo.Options[core.App]{
		Config: origo.Config{
			Name: "Todos", Version: "1.0.0",
			Channels: []core.Channel{
				web.New(web.Config{}),
				cli.New(cli.Config{}),
				mcp.New(mcp.Config{RequireInitialize: true}),
			},
		},
		Register: func(app *core.App) {
			app.Resolver("auth", func(_ context.Context, in tokenInput) (user, core.Err[signInFirst]) {
				if in.Token == "" {
					return user{}, signInFirst{}
				}
				return user{Name: in.Token}, nil
			})
			v1 := app.HTTP("/v1").CLI("todo").Branch()
			h.create = v1.HTTP("POST /todos").CLI("create").MCP("todo_create").Command(store.Create)
			h.get = v1.HTTP("GET /todos/{id}").CLI("get").MCP("todo_get").Command(store.Get)
			h.list = v1.HTTP("GET /todos").CLI("list").MCP("todo_list").Command(store.List)
			h.clear = v1.HTTP("DELETE /todos").CLI("clear", cli.Confirm("Delete all?")).MCP("todo_clear").Command(store.Clear)
			app.HTTP("GET /cookie").Command(func(_ context.Context, in cookieInput) (string, core.NoErrors) {
				return in.Session, nil
			})
		},
	}
}

func TestHTTPCLIMCPAssertions(t *testing.T) {
	store := &todoStore{}
	var h handles
	c := origotest.New(t, newTestOptions(store, &h))

	// HTTP create + custom 201 + Location header + Duration round-trip + Decode.
	var got todo
	c.HTTP("POST /v1/todos",
		origotest.JSON(map[string]any{"title": "Milk", "ttl": "2m30s"}),
		origotest.Header("Authorization", "ada"),
	).OK().Status(http.StatusCreated).
		Header("Location", "/v1/todos/1").
		JSON("id", 1).
		JSON("title", "Milk").
		JSON("ttl", "2m30s").
		JSON("by", "ada").
		Decode(&got)
	if got.TTL != 150*time.Second || got.Title != "Milk" {
		t.Fatalf("Decode = %+v", got)
	}

	// HTTP duplicate -> 409 Conflict + ErrorIs[titleTaken] decodes extra JSON field.
	dup := c.HTTP("POST /v1/todos",
		origotest.JSON(map[string]any{"title": "Milk"}),
		origotest.Header("Authorization", "ada"),
	).Status(http.StatusConflict).Category(core.CategoryConflict).Code("title_taken")
	taken := origotest.ErrorIs[titleTaken](t, dup)
	if taken.Name != "Milk" {
		t.Fatalf("ErrorIs[titleTaken].Name = %q, want Milk", taken.Name)
	}

	// HTTP custom status 402 still maps back to declared CategoryForbidden.
	paid := c.HTTP("POST /v1/todos",
		origotest.JSON(map[string]any{"title": "paid"}),
		origotest.Header("Authorization", "ada"),
	).Status(http.StatusPaymentRequired).Category(core.CategoryForbidden).Code("no_credit")
	_ = origotest.ErrorIs[noCredit](t, paid)

	// HTTP validation error -> Field assertion.
	c.HTTP("POST /v1/todos",
		origotest.JSON(map[string]any{}),
		origotest.Header("Authorization", "ada"),
	).Status(http.StatusBadRequest).Category(core.CategoryInvalid).Field("title", "is required")

	// HTTP query + dotted JSON path + JSONEq + Cookie.
	c.HTTP("GET /v1/todos", origotest.Query("q", "Mi")).OK().
		JSON("items.0.title", "Milk").
		JSONEq(map[string]any{
			"items": []map[string]any{{"id": 1, "title": "Milk", "ttl": "2m30s", "by": "ada"}},
		})
	c.HTTP("GET /cookie", origotest.Cookie(&http.Cookie{Name: "sid", Value: "s-1"})).OK().JSON("", "s-1")

	// CLI create + ErrorIs[titleTaken] + validation error.
	c.CLI("todo", "create", "Bread", "--authorization", "grace").OK().
		JSON("id", 2).
		JSON("title", "Bread").
		JSON("by", "grace")

	cliDup := c.CLI("todo", "create", "Bread", "--authorization", "grace").
		Status(core.ExitCode(titleTaken{})).
		Category(core.CategoryConflict).
		Code("title_taken")
	if got := origotest.ErrorIs[titleTaken](t, cliDup); got.Name != "Bread" {
		t.Fatalf("CLI ErrorIs[titleTaken] = %+v", got)
	}

	c.CLI("todo", "create", "--authorization", "grace").
		Category(core.CategoryInvalid).
		Field("title", "is required")

	// MCP over Streamable HTTP (RequireInitialize: true proves automatic handshake + session).
	c.MCP("todo_create", map[string]any{"title": "Eggs", "ttl": "10s"},
		origotest.Header("Authorization", "linus"),
	).OK().
		JSON("id", 3).
		JSON("title", "Eggs").
		JSON("ttl", "10s").
		JSON("by", "linus")

	c.MCP("todo_get", map[string]any{"id": 999}).
		Status(1).
		Category(core.CategoryNotFound).
		Code("not_found")

	c.MCP("todo_create", map[string]any{}, origotest.Header("Authorization", "linus")).
		Status(1).
		Category(core.CategoryInvalid).
		Field("title", "is required")
}

func TestHTTPTakesAWholeURL(t *testing.T) {
	c := origotest.New(t, origo.Options[core.App]{
		Config: origo.Config{Channels: []core.Channel{web.New(web.Config{})}},
		Register: func(a *core.App) {
			a.HTTP("GET /files/{path...}").Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, r.Host+" "+r.PathValue("path")+" "+r.URL.RawQuery)
			}))
		},
	})
	for target, want := range map[string]string{
		"/files/a?sig=1":                      "localhost a sig=1",
		"http://localhost:8080/files/a?sig=1": "localhost:8080 a sig=1",
		"https://api.test/files/a%20b/c":      "api.test a b/c ",
	} {
		if got := string(c.HTTP("GET " + target).OK().Body); got != want {
			t.Errorf("GET %s = %q, want %q", target, got, want)
		}
	}
}

func TestNewOptionsDoNotMutateCallerConfig(t *testing.T) {
	httpCfg := &web.Config{Title: "Original"}
	cliCfg := &cli.Config{}
	opts := origo.Options[core.App]{
		Config: origo.Config{Channels: []core.Channel{web.New(*httpCfg), cli.New(*cliCfg)}},
		Register: func(app *core.App) {
			app.HTTP("GET /ping").CLI("ping").Command(func(context.Context, core.NoInput) (string, core.NoErrors) {
				return "pong", nil
			})
		},
	}

	c := origotest.New(t, opts, origotest.WithHTTP(web.Config{Title: "Overridden"}))
	c.HTTP("GET /ping").OK().JSON("", "pong")
	c.CLI("ping").OK().JSON("", "pong")

	if httpCfg.Title != "Original" {
		t.Errorf("caller web.Config was mutated: Title = %q", httpCfg.Title)
	}
	if cliCfg.Out != nil || cliCfg.Err != nil {
		t.Error("caller cli.Config streams were mutated")
	}
}

func TestParitySuccessAndFailures(t *testing.T) {
	var h handles
	store := &todoStore{}
	c := origotest.New(t, newTestOptions(store, &h))

	// Seed one item so Get and List return real data across every channel.
	c.HTTP("POST /v1/todos",
		origotest.JSON(map[string]any{"title": "Seed", "ttl": "5s", "meta": map[string]any{"key": "k1"}}),
		origotest.Header("Authorization", "ada"),
	).OK()

	t.Run("get by path param", func(t *testing.T) {
		origotest.Parity(t, c, h.get, getInput{ID: 1})
	})

	t.Run("get not found", func(t *testing.T) {
		origotest.Parity(t, c, h.get, getInput{ID: 999})
	})

	t.Run("list with query param", func(t *testing.T) {
		origotest.Parity(t, c, h.list, listInput{Query: "See"})
	})

	t.Run("create validation error", func(t *testing.T) {
		origotest.Parity(t, c, h.create, createInput{Title: ""}, origotest.With(tokenInput{Token: "ada"}))
	})

	t.Run("create unauthenticated", func(t *testing.T) {
		origotest.Parity(t, c, h.create, createInput{Title: "Anon"})
	})

	t.Run("create custom 402 forbidden", func(t *testing.T) {
		origotest.Parity(t, c, h.create, createInput{Title: "paid"}, origotest.With(tokenInput{Token: "ada"}))
	})

	t.Run("create duplicate dynamic error", func(t *testing.T) {
		origotest.Parity(t, c, h.create, createInput{Title: "Seed"}, origotest.With(tokenInput{Token: "ada"}))
	})

	t.Run("create non-textual struct and duration parity", func(t *testing.T) {
		// Stateless echo command verifies identical output across Call, HTTP, CLI, and MCP.
		var echo *core.Command[createInput, todo]
		ec := origotest.New(t, origo.Options[core.App]{
			Config: origo.Config{Channels: []core.Channel{web.New(web.Config{}), cli.New(cli.Config{}), mcp.New(mcp.Config{})}},
			Register: func(app *core.App) {
				app.Resolver("auth", func(_ context.Context, in tokenInput) (user, core.Err[signInFirst]) {
					if in.Token == "" {
						return user{}, signInFirst{}
					}
					return user{Name: in.Token}, nil
				})
				echo = app.HTTP("POST /echo").CLI("echo").MCP("echo").Command(func(_ context.Context, in createInput) (todo, core.NoErrors) {
					return todo{ID: 7, Title: in.Title, TTL: in.TTL, Meta: in.Meta, By: in.User.Name}, nil
				})
			},
		})
		origotest.Parity(t, ec, echo, createInput{
			Title: "Hello",
			TTL:   45 * time.Second,
			Meta:  &tag{Key: "v1"},
		}, origotest.With(tokenInput{Token: "ada"}))
	})

	t.Run("no-output command with cli.Confirm", func(t *testing.T) {
		origotest.Parity(t, c, h.clear, struct {
			User user `ext:"auth"`
		}{}, origotest.With(tokenInput{Token: "ada"}))
	})
}

func TestWithChannelOptionsAndBodyContentType(t *testing.T) {
	c := origotest.New(t, origo.Options[core.App]{
		Register: func(app *core.App) {
			app.HTTP("POST /echo").CLI("echo").MCP("echo").Command(func(_ context.Context, in struct {
				Text string `json:"text"`
			}) (string, core.NoErrors) {
				return in.Text, nil
			})
		},
	}, origotest.WithHTTP(web.Config{}), origotest.WithCLI(cli.Config{}), origotest.WithMCP(mcp.Config{}))

	c.HTTP("POST /echo", origotest.Body([]byte("text=hi")), origotest.ContentType("text/plain")).
		Status(http.StatusUnsupportedMediaType).
		Category(core.CategoryInvalid)

	c.HTTP("POST /echo", origotest.JSON(map[string]any{"text": "hi"})).
		OK().
		JSONEq(`"hi"`)

	c.CLI("echo", "--text=hi").OK().JSONEq([]byte(`"hi"`))
	c.MCP("echo", map[string]any{"text": "hi"}).OK().JSON("", "hi")
}

type spyTB struct {
	testing.TB
	errs []string
}

func (s *spyTB) Helper() {}
func (s *spyTB) Errorf(format string, args ...any) {
	s.errs = append(s.errs, fmt.Sprintf(format, args...))
}

func TestAssertionsReportFailures(t *testing.T) {
	spy := &spyTB{TB: t}
	var h handles
	c := origotest.New(spy, newTestOptions(&todoStore{}, &h))

	res := c.HTTP("POST /v1/todos", origotest.JSON(map[string]any{}), origotest.Header("Authorization", "ada"))
	res.OK().
		Status(http.StatusCreated).
		Category(core.CategoryNotFound).
		Code("wrong_code").
		Field("missing", "x").
		Field("title", "wrong message").
		Header("Location", "/x").
		JSON("missing.path", 1)
	_ = origotest.ErrorIs[notFound](spy, res)

	if len(spy.errs) != 9 {
		t.Fatalf("spy recorded %d errors, want 9:\n%s", len(spy.errs), strings.Join(spy.errs, "\n"))
	}
}
