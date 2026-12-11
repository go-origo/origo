package core

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/openapi"
)

type testChannel struct {
	name   string
	attach func(*Built) error
	built  *Built
}

func (c *testChannel) Name() string { return c.name }
func (c *testChannel) Attach(_ channel.Key, b *Built) error {
	c.built = b
	if c.attach != nil {
		return c.attach(b)
	}
	return nil
}

type receiverChannel struct {
	*testChannel
	mount func([]channel.HTTPMounter) error
}

func (c *receiverChannel) Mount(_ channel.Key, m []channel.HTTPMounter) error {
	return c.mount(m)
}

type mountedChannel struct{ *testChannel }

func (*mountedChannel) MountHTTP(channel.Key) (string, http.Handler) {
	return "/mcp", nil
}

func emptyCommand(context.Context, NoInput) (NoOutput, NoErrors) { return NoOutput{}, nil }
func passThrough(ctx context.Context, _ NoInput, next Next) NoErrors {
	return next(ctx)
}

func requireError(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("got %v, want an error containing %q", err, want)
	}
}

func requireBuild(t *testing.T, app interface{ Build() error }) {
	t.Helper()
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
}

func TestBuildLifecycle(t *testing.T) {
	var events []string
	mcp := &mountedChannel{&testChannel{name: "mcp", attach: func(b *Built) error {
		events = append(events, "attach mcp")
		if len(b.Commands) != 1 {
			t.Errorf("MCP got %d commands", len(b.Commands))
		}
		return nil
	}}}
	web := &receiverChannel{
		testChannel: &testChannel{name: "http", attach: func(b *Built) error {
			events = append(events, "attach http")
			if len(b.Commands) != 1 {
				t.Errorf("HTTP got %d commands", len(b.Commands))
			}
			doc := new(openapi.Document)
			b.EditOpenAPI(doc)
			if doc.Info.Title != "hooks" {
				t.Error("OpenAPI hook did not run")
			}
			return nil
		}},
		mount: func(m []channel.HTTPMounter) error {
			events = append(events, "mount")
			if len(m) != 1 || m[0] != mcp || mcp.built == nil {
				t.Errorf("mount got %v before MCP attachment", m)
			}
			return nil
		},
	}
	app := New(channel.Key{}, App{}, web, mcp)
	app.OnOpenAPI(func(d *openapi.Document) { d.Info.Title = "hooks" })
	cmd := app.HTTP("GET /health").Command(emptyCommand)
	app.MCP("ping").Command(emptyCommand)
	app.OnBuild(func(info *Info) error {
		events = append(events, "hook "+info.String())
		_, err := cmd.Call(context.Background(), NoInput{})
		requireError(t, err, "Call needs Build first")
		return nil
	})
	requireBuild(t, app)
	requireBuild(t, app)
	want := []string{"hook GET /health", "hook ping", "attach http", "attach mcp", "mount"}
	if !slices.Equal(events, want) {
		t.Fatalf("events %v, want %v", events, want)
	}
	cmds := app.Commands()
	cmds[0] = nil
	if app.Commands()[0] == nil {
		t.Fatal("Commands exposes its backing array")
	}
	ch, err := app.Channel(channel.Key{}, "http")
	if err != nil || ch != web {
		t.Fatalf("Channel = %v, %v", ch, err)
	}
}

func TestBuildPublication(t *testing.T) {
	app := New(channel.Key{}, App{})
	cmd := app.Command(emptyCommand)
	start, finish := make(chan struct{}), make(chan struct{})
	app.OnBuild(func(*Info) error {
		close(start)
		<-finish
		panic("hook failed")
	})
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range cap(errs) {
		wg.Go(func() { errs <- app.Build() })
	}
	<-start
	_, err := cmd.Call(context.Background(), NoInput{})
	requireError(t, err, "Call needs Build first")
	func() {
		defer func() {
			if p := recover(); p == nil || !strings.Contains(p.(string), "already built") {
				t.Errorf("change while building panicked with %v", p)
			}
		}()
		app.OnBuild(nil)
	}()
	close(finish)
	wg.Wait()
	close(errs)
	var buildErr error
	for err := range errs {
		requireError(t, err, "hook failed")
		if buildErr != nil && err != buildErr {
			t.Fatal("Build returned different errors")
		}
		buildErr = err
	}
	if app.Commands() != nil {
		t.Fatal("Commands returned commands after a failed Build")
	}
	if _, err := cmd.Call(context.Background(), NoInput{}); err != buildErr {
		t.Fatalf("Call returned %v, want the build error", err)
	}
}

type SetupExtension[S any] struct {
	Ext[S]
	buildErr *error
}

func (e *SetupExtension[S]) Setup(app *App) error {
	*e.buildErr = app.Build()
	return nil
}

type OtherExtension[S any] struct{ Ext[S] }

type extendedApp struct {
	Core[extendedApp]
	SetupExtension[extendedApp]
	OtherExtension[extendedApp]
}

func TestBuildDuringSetupAndChain(t *testing.T) {
	var setupErr, chainErr error
	app := New(channel.Key{}, extendedApp{SetupExtension: SetupExtension[extendedApp]{buildErr: &setupErr}})
	app.Chain(func(chain *App) {
		chainErr = chain.Build()
		chain.With(passThrough)
	}).Command(emptyCommand)
	requireError(t, setupErr, "origo: cannot call Build inside Setup or Chain")
	requireError(t, chainErr, "origo: cannot call Build inside Setup or Chain")
	requireBuild(t, app)
}

type badExtensionApp struct {
	Core[badExtensionApp]
	*OtherExtension[badExtensionApp]
	hidden int
}

type namedCoreApp struct{ Named Core[namedCoreApp] }

func TestNewValidation(t *testing.T) {
	if New(channel.Key{}, 1) != nil || New(channel.Key{}, (*App)(nil)) != nil {
		t.Fatal("New accepted a non-struct app")
	}
	requireError(t, New(channel.Key{}, namedCoreApp{}).Named.Build(), "anonymously embed")
	config := badExtensionApp{hidden: 1}
	app := New(channel.Key{}, config, (*testChannel)(nil), &testChannel{name: "cli"}, &testChannel{name: "cli"})
	if app.hidden != config.hidden {
		t.Fatal("configuration changed")
	}
	err := app.Build()
	for _, want := range []string{"app_test.go:", "embed by value", "must be exported", "channel is nil", "registered twice"} {
		requireError(t, err, want)
	}
}

func TestBuildRejectsRegistrationsBeforeHooks(t *testing.T) {
	attached := false
	app := New(channel.Key{}, App{}, &testChannel{name: "http", attach: func(*Built) error { attached = true; return nil }})
	var nilMiddleware func(context.Context, NoInput, Next) NoErrors
	var nilCommand func(context.Context, NoInput) (NoOutput, NoErrors)
	app.With(nilMiddleware).Command(emptyCommand)
	app.WithHTTP(nilMiddleware).Command(emptyCommand)
	app.WithCLI(nilMiddleware).Command(emptyCommand)
	app.WithMCP(nilMiddleware).Command(emptyCommand)
	app.Chain(nil).Command(emptyCommand)
	app.Command(nilCommand)
	app.Resolver("nil", nilCommand)
	app.Set(nil, 1).Command(emptyCommand)
	app.Set([]int{}, 1).Command(emptyCommand)
	app.Set(struct{ K any }{K: []int{}}, 1).Command(emptyCommand)
	app.Rule[int]("nil", nil)
	app.Rule("required", func(int, string) error { return nil })
	app.OnBuild(nil)
	app.OnOpenAPI(nil)
	app.Type[int](Schema{})
	app.Type[time.Duration](Schema{Type: "string"})
	app.Type[time.Duration](Schema{})
	app.Type[time.Time](Schema{})
	app.OnBuild(func(*Info) error { t.Error("hook ran on invalid app"); return nil })
	err := app.Build()
	for _, want := range []string{"middleware is nil", "Chain callback is nil", "command is nil", "resolver is nil", "comparable key", "nil check", `rule "required" can't be added`, "OnBuild hook is nil", "OnOpenAPI hook is nil", "int must read", "time.Duration is already registered"} {
		requireError(t, err, want)
	}
	if attached {
		t.Fatal("invalid app attached a channel")
	}
}

func TestBuildChainValidation(t *testing.T) {
	app := New(channel.Key{}, App{}, &testChannel{name: "http"})
	app.Doc(Doc{})
	app.WithHTTP(passThrough).CLI("absent").Command(emptyCommand)
	app.WithMCP(passThrough).Command(emptyCommand)
	app.CLI("empty").Branch().HTTP("/nested").Branch()
	reused := app.HTTP("GET /dupe")
	reused.Command(emptyCommand)
	reused.Command(emptyCommand)
	app.HTTP("GET /dupe").Command(emptyCommand)
	app.HTTP("GET /one").HTTP("GET /two").Command(emptyCommand)
	err := app.Build()
	for _, want := range []string{"isn't closed", "WithHTTP has no HTTP commands", "doesn't have the channel CLI", "doesn't have the channel MCP", "branch has no commands", "already closed", "already used at", "HTTP is already in this chain"} {
		requireError(t, err, want)
	}
}

func TestBuildHooksMustPassBeforeAttach(t *testing.T) {
	app := New(channel.Key{}, App{}, &testChannel{name: "http", attach: func(*Built) error {
		t.Error("channel attached after a failed hook")
		return nil
	}})
	app.HTTP("GET /").Command(emptyCommand)
	cause := errors.New("stop build")
	app.OnBuild(func(*Info) error { return cause })
	if err := app.Build(); !errors.Is(err, cause) {
		t.Fatalf("Build = %v", err)
	}
}

func TestHTTPViewsAndPrefixes(t *testing.T) {
	type input struct {
		ID int `json:"id" http:"path=key"`
	}
	app := New(channel.Key{}, App{}, &testChannel{name: "http"}, &testChannel{name: "cli"})
	base := app.HTTP("/v1").CLI("v1").Set("owner", "base").Branch()
	nested := base.HTTP("/things").Branch()
	nested.HTTP("HEAD /{key}").CLI("get").Set("owner", "head").Command(func(_ context.Context, in input) (int, NoErrors) {
		return in.ID, nil
	})
	nested.HTTP("OPTIONS /").Command(emptyCommand)
	requireBuild(t, app)
	info := app.Commands()[0]
	if info.Address("http") != "/v1/things/{key}" || info.Method("http") != "HEAD" || info.Address("cli") != "v1 get" {
		t.Fatalf("unexpected addresses for %v", info)
	}
	if v, ok := info.Value("owner"); !ok || v != "head" {
		t.Fatalf("metadata = %v, %v", v, ok)
	}
	if _, ok := info.For("mcp"); ok {
		t.Fatal("unexposed view exists")
	}
	var views []string
	for name, v := range info.Views() {
		views = append(views, name)
		v.Fields[0].Name = "changed"
	}
	v, _ := info.For("http")
	if v.Fields[0].Name != "id" || !reflect.DeepEqual(views, []string{"", "http", "cli"}) {
		t.Fatalf("view fields %v or view order %q", v.Fields, views)
	}
	out, err := info.Run(channel.Key{}, context.Background(), "http", channel.Request{
		Read: func(string) (channel.Raw, bool, error) { return channel.Raw{Text: []string{"42"}}, true, nil },
	})
	if err != nil || out != 42 {
		t.Fatalf("Run = %v, %v", out, err)
	}
}

func TestHTTPPlanRejections(t *testing.T) {
	type body struct {
		Name string `json:"name" http:"body"`
	}
	type path struct {
		ID int `json:"id" http:"path"`
	}
	app := New(channel.Key{}, App{}, &testChannel{name: "http"})
	for _, method := range []string{"GET", "DELETE", "HEAD", "OPTIONS"} {
		app.HTTP(method + " /items").Command(func(context.Context, body) (NoOutput, NoErrors) { return NoOutput{}, nil })
	}
	app.HTTP("GET /{unknown}").Command(func(context.Context, path) (NoOutput, NoErrors) { return NoOutput{}, nil })
	err := app.Build()
	for _, want := range []string{"GET cannot use a body", "DELETE cannot use a body", "HEAD cannot use a body", "OPTIONS cannot use a body", "has no matching {id}", "{unknown} has no matching input"} {
		requireError(t, err, want)
	}
}

func TestWSAndGRPCAddresses(t *testing.T) {
	type in struct {
		ID int `json:"id" grpc:"field=1"`
	}
	cmd := func(context.Context, in) (NoOutput, NoErrors) { return NoOutput{}, nil }
	app := New(channel.Key{}, App{}, &testChannel{name: "ws"}, &testChannel{name: "grpc"})
	todos := app.WS("todo").GRPC("todo.v1.Todos").Branch()
	c := todos.WS("get").GRPC("Get").Command(cmd)
	app.WS("ping").GRPC("health.v1.Health/Check").Command(cmd)
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	if got := c.Info().Address("ws"); got != "todo.get" {
		t.Fatalf("ws address = %q", got)
	}
	if got := c.Info().Address("grpc"); got != "todo.v1.Todos/Get" {
		t.Fatalf("grpc address = %q", got)
	}
}

func TestWSAndGRPCBuildErrors(t *testing.T) {
	cmd := func(context.Context, NoInput) (NoOutput, NoErrors) { return NoOutput{}, nil }
	for name, f := range map[string]func(*App){
		"ws address":   func(a *App) { a.WS("bad name").Command(cmd) },
		"grpc address": func(a *App) { a.GRPC("todo.v1.Todos/Get/x").Command(cmd) },
		"grpc prefix":  func(a *App) { a.GRPC("todo/v1").Branch().GRPC("Get").Command(cmd) },
		"handler ws":   func(a *App) { a.HTTP("GET /x").WS("x").Handler(http.NotFoundHandler()) },
		"field number": func(a *App) {
			a.WS("x").Command(func(context.Context, struct {
				A int `json:"a" grpc:"field=19500"`
			}) (NoOutput, NoErrors) {
				return NoOutput{}, nil
			})
		},
	} {
		app := New(channel.Key{}, App{}, &testChannel{name: "ws"}, &testChannel{name: "grpc"}, &testChannel{name: "http"})
		f(app)
		if err := app.Build(); err == nil {
			t.Errorf("%s: Build succeeded, want error", name)
		}
	}
}

func TestWSAndGRPCWithExtensions(t *testing.T) {
	type extApp struct {
		Core[extApp]
		OtherExtension[extApp]
	}
	app := New(channel.Key{}, extApp{}, &testChannel{name: "ws"}, &testChannel{name: "grpc"})
	app.WS("x").GRPC("x.v1.X/Y").WithWS(passThrough).WithGRPC(passThrough).Command(emptyCommand)
	requireBuild(t, app)
}

func TestAddressValidatorParity(t *testing.T) {
	origPrefixes := map[string]*regexp.Regexp{
		"http": regexp.MustCompile(`^(/[^/\s]+)+$`),
		"cli":  regexp.MustCompile(`^[^\s-]\S*( [^\s-]\S*)*$`),
		"mcp":  regexp.MustCompile(`^[A-Za-z0-9_-]+$`),
		"ws":   regexp.MustCompile(`^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)*$`),
		"grpc": regexp.MustCompile(`^[A-Za-z_]\w*(\.[A-Za-z_]\w*)*$`),
	}
	origAddresses := map[string]*regexp.Regexp{
		"http": regexp.MustCompile(`^(GET|POST|PUT|PATCH|DELETE|HEAD|OPTIONS) /\S*$`),
		"cli":  origPrefixes["cli"],
		"mcp":  origPrefixes["mcp"],
		"cron": regexp.MustCompile(`^\S.*$`),
		"ws":   origPrefixes["ws"],
		"grpc": regexp.MustCompile(`^([A-Za-z_]\w*(\.[A-Za-z_]\w*)*/)?[A-Za-z_]\w*$`),
	}

	samples := []string{
		"", " ", "\t", "\n", "\r", "\f", "\v", "\x00", "\xff", "\xc3\x28", "π", "😀",
		"/", "//", "/a", "/a/", "//a", "/a/b", "/a//b", "/a b", "/a\tb", "/a\nb", "/a\vb", "/π/😀",
		"GET /", "POST /todos", "PUT /a/b/{id}", "PATCH /x", "DELETE /x", "HEAD /", "OPTIONS /",
		"TRACE /", "get /", "GET  /", "GET /a b", "GET /a\tb", "GET /a\nb", "GET /a\vb", "GET /π", "GET ", "GET", " GET /",
		"todo", "todo create", "todo-1 create-2", "todo  create", " todo", "todo ", "-todo", "todo -create",
		"todo\tcreate", "todo\ncreate", "todo\vcreate", "π β", "a\xff b",
		"todo_create", "todo-create", "A0_z-", "todo.create", "todo..create", ".todo", "todo.", "todo create", "π",
		"a", "_a", "a_1", "1a", "a.b", "a.1b", "a._1.B2", "a..b", ".a", "a.",
		"Get", "_Get", "1Get", "svc/Get", "todo.v1.Todos/Create", "todo.v1.Todos/Create/Extra",
		"/Create", "todo.v1.Todos/", "todo.1v.Todos/Create", "todo.v1.Todos/1Create", "todo.v1.Todos/Create\n",
		"@every 1m", "*/5 * * * *", " @every 1m", "\t@every 1m", "\n@every 1m", "\v@every 1m",
		"@every\r1m", "@every\n1m", "a\nb", "π\rβ", "\xff\n", "\xff\r",
	}
	for b := range byte(128) {
		ch := string(b)
		samples = append(samples,
			"/"+ch,
			"/a"+ch+"b",
			"GET /"+ch,
			ch+"cmd",
			"a"+ch+"b",
			"a "+ch+"b",
			"a."+ch,
			"svc/"+ch+"M",
			ch+"every 1m",
			"@every"+ch+"1m",
		)
	}

	for ch, re := range origPrefixes {
		for _, s := range samples {
			if got, want := matchPrefix(ch, s), re.MatchString(s); got != want {
				t.Errorf("matchPrefix(%q, %q) = %t, want %t", ch, s, got, want)
			}
		}
	}
	for ch, re := range origAddresses {
		for _, s := range samples {
			if got, want := matchAddress(ch, s), re.MatchString(s); got != want {
				t.Errorf("matchAddress(%q, %q) = %t, want %t", ch, s, got, want)
			}
		}
	}
	if matchPrefix("unknown", "x") || matchAddress("unknown", "x") {
		t.Error("unknown channel matched")
	}
}

func TestBuildTrimsBuildOnlyState(t *testing.T) {
	httpCh := &testChannel{name: "http"}
	app := New(channel.Key{}, App{}, httpCh)
	app.Type[time.Duration](Schema{Type: "string", Format: "duration"})
	app.Rule("nonempty", func(s string, _ string) error {
		if s == "" {
			return errors.New("empty")
		}
		return nil
	})
	app.OnBuild(func(*Info) error { return nil })
	app.OnOpenAPI(func(doc *openapi.Document) { doc.Info.Title = "lazy-spec" })
	branch := app.HTTP("/v1").Branch()
	branch.HTTP("GET /ping").Command(emptyCommand)
	requireBuild(t, app)

	s := app.n.shared
	if s.onBuild != nil || s.branches != nil || s.nodes != nil {
		t.Fatalf("build-only fields retained: onBuild=%v branches=%v nodes=%v", s.onBuild, s.branches, s.nodes)
	}
	// Verify lazy post-Build hooks and lookups remain functional.
	doc := &openapi.Document{}
	httpCh.built.EditOpenAPI(doc)
	if doc.Info.Title != "lazy-spec" {
		t.Fatalf("EditOpenAPI after Build = %q, want lazy-spec", doc.Info.Title)
	}
	if !httpCh.built.HasChannel(channel.Key{}, "http") {
		t.Fatal("HasChannel lost http after Build")
	}
	if schema := httpCh.built.Schemas("#/components/schemas/").Type(reflect.TypeFor[time.Duration]()); schema.Format != "duration" {
		t.Fatalf("Schemas after Build = %+v", schema)
	}
}

func TestDocTags(t *testing.T) {
	tags := []string{"todos", "admin"}
	app := New(channel.Key{}, App{})
	app.Doc(Doc{Summary: "List", Tags: tags}).Command(emptyCommand)
	tags[0] = "changed"
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	if got := app.Commands()[0].Doc.Tags; !slices.Equal(got, []string{"todos", "admin"}) {
		t.Fatalf("Tags = %v, want [todos admin]", got)
	}

	bad := New(channel.Key{}, App{})
	bad.Doc(Doc{Tags: []string{"todos", " "}}).CLI("empty").Command(emptyCommand)
	bad.Doc(Doc{Tags: []string{"todos", "todos"}}).CLI("repeated").Command(emptyCommand)
	bad.Doc(Doc{Tags: []string{"todos"}}).Branch().CLI("branch").Command(emptyCommand)
	err := bad.Build()
	for _, want := range []string{"app_test.go:", `Doc tag 1 is empty`, `Doc tag "todos" is repeated`, "Doc is only for a command"} {
		requireError(t, err, want)
	}
}
