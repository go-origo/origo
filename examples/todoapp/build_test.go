package main

import (
	"context"
	"strings"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/examples/todoapp/app"
	"github.com/go-origo/origo/examples/todoapp/auth"
	"github.com/go-origo/origo/examples/todoapp/config"
	"github.com/go-origo/origo/examples/todoapp/money"
	"github.com/go-origo/origo/examples/todoapp/todos"
	"github.com/go-origo/origo/web"
)

func echo[T any](_ context.Context, _ T) (string, core.NoErrors)           { return "", nil }
func output[T any](context.Context, core.NoInput) (out T, _ core.NoErrors) { return out, nil }
func fails[F core.Failure](context.Context, core.NoInput) (string, core.Err[F]) {
	return "", nil
}
func rule[T any](ctx context.Context, _ T, next core.Next) core.NoErrors { return next(ctx) }

type sharedTitleTransform struct {
	Title string `json:"title"`
}

func (in *sharedTitleTransform) InTransform(context.Context) error {
	in.Title = strings.TrimSpace(in.Title)
	return nil
}

type (
	noTag struct{ User auth.User }
	typo  struct {
		User auth.User `etx:"auth"`
	}
	wrongName struct {
		User auth.User `ext:"aut"`
	}
	wrongType struct {
		User string `ext:"auth"`
	}
	asJSON struct {
		User auth.User `json:"user"`
	}
	asPointer struct {
		User *auth.User `json:"user"`
	}
	asMap struct {
		Users map[string][]*auth.User `json:"users"`
	}
	asOptionalJSON struct {
		User auth.OptionalUser `json:"user"`
	}
	pointerExt struct {
		User *auth.User `ext:"auth"`
	}
	twoTags struct {
		User auth.User `ext:"auth" json:"user"`
	}
	hidden struct {
		user auth.User `ext:"auth"`
	}
	item struct {
		User auth.User `ext:"auth"`
	}
	nested struct {
		Items []item `json:"items"`
	}
	deepNoTag struct {
		Items []struct{ X string } `json:"items"`
	}
	tree struct {
		Name     string `json:"name"`
		Children []tree `json:"children"`
	}
	base struct {
		User auth.User `ext:"auth"`
	}
	embedded struct {
		base
		Title string `json:"title"`
	}
	noChannel struct {
		X string `header:"X"`
	}
	badKind struct {
		X string `json:"x" http:"qurey=x"`
	}
	onlyQuery struct {
		X string `http:"query=x"`
	}
	forgeable struct {
		Token string `json:"token" http:"header=Authorization"`
	}
	otherTitle struct {
		Title int `json:"title"`
	}
	unknownRule struct {
		X string `json:"x" validate:"iban"`
	}
	wrongRule struct {
		X string `json:"x" validate:"positive"`
	}
	helpFlag struct {
		Help string `json:"help"`
	}

	Copied struct {
		core.NotFound[todos.TodoNotFound]
	}
	BadCode struct {
		core.NotFound[BadCode] `code:"Bad Code"`
	}
	OldStatus struct {
		core.NotFound[OldStatus] `status:"402"`
	}
	BadStatus struct {
		core.NotFound[BadStatus] `http:"status=200"`
	}
	Clash struct {
		core.NotFound[Clash]
		Title string `json:"title"`
	}
	Untagged struct {
		core.NotFound[Untagged]
		Max int
	}

	leaks struct {
		Token      string
		todos.Todo `result:"*"`
	}
	inner struct {
		Token string `http:"header=X-Token"`
	}
	ignored struct {
		Status int `http:"status=201"`
		inner  `result:"*"`
	}
	inList struct {
		Items []inner `json:"items"`
	}
)

var _ = hidden{}.user

func TestBuildErrors(t *testing.T) {
	ok := echo[core.NoInput]
	for name, c := range map[string]struct {
		do   func(*app.App)
		want string
	}{
		"no tag":           {func(a *app.App) { a.HTTP("POST /x").Command(echo[noTag]) }, "must say where it comes from"},
		"typo in ext":      {func(a *app.App) { a.HTTP("POST /x").Command(echo[typo]) }, "must say where it comes from"},
		"wrong ext name":   {func(a *app.App) { a.HTTP("POST /x").Command(echo[wrongName]) }, `no resolver gives ext:"aut"`},
		"wrong ext type":   {func(a *app.App) { a.HTTP("POST /x").Command(echo[wrongType]) }, "of type string"},
		"user from JSON":   {func(a *app.App) { a.HTTP("POST /x").Command(echo[asJSON]) }, "only a resolver can give it"},
		"user pointer":     {func(a *app.App) { a.HTTP("POST /x").Command(echo[asPointer]) }, "only a resolver can give it"},
		"users in a map":   {func(a *app.App) { a.HTTP("POST /x").Command(echo[asMap]) }, "only a resolver can give it"},
		"optional in JSON": {func(a *app.App) { a.HTTP("POST /x").Command(echo[asOptionalJSON]) }, "only a resolver can give it"},
		"pointer ext":      {func(a *app.App) { a.HTTP("POST /x").Command(echo[pointerExt]) }, "of type *auth.User"},
		"user in a rule":   {func(a *app.App) { a.With(rule[asJSON]).HTTP("POST /x").Command(ok) }, "only a resolver can give it"},
		"ext and json":     {func(a *app.App) { a.HTTP("POST /x").Command(echo[twoTags]) }, "can't be beside json"},
		"private ext":      {func(a *app.App) { a.HTTP("POST /x").Command(echo[hidden]) }, "must be exported"},
		"nested ext":       {func(a *app.App) { a.HTTP("POST /x").Command(echo[nested]) }, "only on the fields of an input"},
		"nested, no tag":   {func(a *app.App) { a.HTTP("POST /x").Command(echo[deepNoTag]) }, "needs json"},
		"no channel":       {func(a *app.App) { a.HTTP("POST /x").Command(echo[noChannel]) }, "has no channel"},
		"wrong kind":       {func(a *app.App) { a.HTTP("POST /x").Command(echo[badKind]) }, `http has no "qurey"`},
		"query, no json":   {func(a *app.App) { a.HTTP("POST /x").Command(echo[onlyQuery]) }, "needs json too"},
		"forgeable token":  {func(a *app.App) { a.With(rule[forgeable]).HTTP("POST /x").Command(ok) }, "cannot also have json"},
		"other type":       {func(a *app.App) { a.With(rule[otherTitle]).HTTP("POST /x").Command((&todos.Service{}).Create) }, "also in another input"},
		"shared with InTransform": {func(a *app.App) {
			a.With(rule[sharedTitleTransform]).HTTP("POST /x").Command((&todos.Service{}).Create)
		}, "InTransform"},
		"unknown rule":      {func(a *app.App) { a.HTTP("POST /x").Command(echo[unknownRule]) }, `unknown rule "iban"`},
		"rule, wrong type":  {func(a *app.App) { a.HTTP("POST /x").Command(echo[wrongRule]) }, "is for money.Money, not string"},
		"reserved flag":     {func(a *app.App) { a.Public().CLI("x").Command(echo[helpFlag]) }, "--help"},
		"copied error":      {func(a *app.App) { a.HTTP("GET /x").Command(fails[Copied]) }, "write [Copied]"},
		"bad code":          {func(a *app.App) { a.HTTP("GET /x").Command(fails[BadCode]) }, "Bad Code"},
		"status, no http":   {func(a *app.App) { a.HTTP("GET /x").Command(fails[OldStatus]) }, "has no channel"},
		"wrong status":      {func(a *app.App) { a.HTTP("GET /x").Command(fails[BadStatus]) }, "wrong status"},
		"reserved name":     {func(a *app.App) { a.HTTP("GET /x").Command(fails[Clash]) }, "reserved field"},
		"error, no tag":     {func(a *app.App) { a.HTTP("GET /x").Command(fails[Untagged]) }, "needs either json"},
		"output, no tag":    {func(a *app.App) { a.HTTP("GET /x").Command(output[leaks]) }, "Token has no tag"},
		"output, ignored":   {func(a *app.App) { a.HTTP("GET /x").Command(output[ignored]) }, "must be exported"},
		"output, in a list": {func(a *app.App) { a.HTTP("GET /x").Command(output[inList]) }, "would be ignored"},
		"open chain":        {func(a *app.App) { a.WithAuth(); a.HTTP("GET /x").Command(ok) }, "isn't closed"},
		"closed twice":      {func(a *app.App) { x := a.WithAuth().HTTP("GET /x"); x.Command(ok); x.Command(ok) }, "already closed"},
		"empty branch":      {func(a *app.App) { a.WithAuth().Branch() }, "has no commands"},
		"same channel":      {func(a *app.App) { a.HTTP("GET /x").HTTP("GET /y").Command(ok) }, "HTTP is already in this chain"},
		"no method":         {func(a *app.App) { a.HTTP("/x").Command(ok) }, `such as "POST /todos"`},
		"wrong method":      {func(a *app.App) { a.HTTP("PSOT /x").Command(ok) }, `such as "POST /todos"`},
		"prefix, method":    {func(a *app.App) { a.HTTP("GET /x").Branch().HTTP("GET /y").Command(ok) }, `such as "/admin"`},
		"prefix, doc":       {func(a *app.App) { a.Doc(core.Doc{Summary: "x"}).Branch().HTTP("GET /y").Command(ok) }, "Doc is only for a command"},
		"same address":      {func(a *app.App) { a.HTTP("GET /x").Command(ok); a.HTTP("GET /x").Command(ok) }, "already used at build_test.go"},
		"conflicting paths": {func(a *app.App) {
			a.Public().HTTP("GET /{id}/x").Command(echo[todos.TodoID])
			a.Public().HTTP("GET /y/{id}").Command(echo[todos.TodoID])
		}, "conflicts"},
		"path, no field":          {func(a *app.App) { a.HTTP("GET /{id}").Command(ok) }, "no matching input field"},
		"missing channel":         {func(a *app.App) { a.MCP("x").Command(ok) }, "doesn't have the channel MCP"},
		"mw missing channel":      {func(a *app.App) { a.WithMCP(rule[core.NoInput]).HTTP("GET /x").Public().Command(ok) }, "doesn't have the channel MCP"},
		"mw wrong command":        {func(a *app.App) { a.WithCLI(rule[core.NoInput]).HTTP("GET /x").Public().Command(ok) }, "WithCLI has no CLI commands"},
		"mw empty channel branch": {func(a *app.App) { a.WithCLI(rule[core.NoInput]).Branch().HTTP("GET /x").Public().Command(ok) }, "WithCLI has no CLI commands"},
		"missing auth":            {func(a *app.App) { a.HTTP("GET /x").Command(ok) }, "missing login check"},
		"public with auth":        {func(a *app.App) { a.WithAuth().Public().HTTP("GET /x").Command(ok) }, "marked .Public(), but still requires login"},
		"public with user":        {func(a *app.App) { a.Public().HTTP("POST /x").Command((&todos.Service{}).Create) }, "marked .Public(), but still requires login"},
		"same resolver":           {func(a *app.App) { a.Resolver("auth", output[auth.User]); a.HTTP("GET /x").Command(ok) }, "only one can give"},
		"rule twice":              {func(a *app.App) { a.Rule("positive", func(money.Money, string) error { return nil }) }, `rule "positive" for money.Money is already registered`},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := newApp(auth.Config{FindUser: config.FindUser}, origo.Config{
				Channels: []core.Channel{
					web.New(web.Config{}),
					cli.New(cli.Config{}),
				},
			}, c.do)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got  %v\nwant %s", err, c.want)
			}
			if !strings.Contains(err.Error(), "build_test.go:") {
				t.Errorf("no line in: %v", err)
			}
		})
	}

	// The command without a channel needs no login check: clients do not reach it, as the
	// job of a module.
	a, err := newApp(auth.Config{FindUser: config.FindUser}, origo.Config{
		Channels: []core.Channel{
			web.New(web.Config{}),
			cli.New(cli.Config{}),
		},
	}, func(a *app.App) {
		a.Public().HTTP("POST /tree").Command(echo[tree])
		a.HTTP("POST /embedded").Command(echo[embedded])
		a.Command(ok)
		a.Rule("positive", func(string, string) error { return nil }) // same name, other type: an overload
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		r := recover()
		s, ok := r.(string)
		if !ok || !strings.Contains(s, "build_test.go:") {
			t.Errorf("no panic after Build, or no line: %v", r)
		}
	}()
	a.WithAuth()
}

type (
	bare   struct{ core.Core[bare] }
	copied struct {
		core.Core[copied]
		auth.Auth[bare]
	}
	A     struct{ X int }
	B     struct{ X int }
	needB struct {
		B B `ext:"c"`
	}
	needA struct {
		A A `ext:"c"`
	}
)

func TestWithoutExtension(t *testing.T) {
	for name, f := range map[string]func(*bare){
		"tag":    func(a *bare) { a.HTTP("POST /x").Command((&todos.Service{}).Create) },
		"no tag": func(a *bare) { a.HTTP("POST /x").Command(echo[noTag]) },
		"typo":   func(a *bare) { a.HTTP("POST /x").Command(echo[typo]) },
	} {
		if _, err := origo.New(origo.Options[bare]{Config: origo.Config{Channels: []core.Channel{web.New(web.Config{})}}, Register: f}); err == nil {
			t.Errorf("%s: the user could come from a client", name)
		}
	}
	if _, err := newApp(auth.Config{}, origo.Config{}, nil); err == nil || !strings.Contains(err.Error(), "FindUser") {
		t.Fatalf("expected FindUser error, got %v", err)
	}
	if _, err := origo.New(origo.Options[copied]{Configure: func(cfg *origo.Config, _ *origo.Env) {
		origo.Section[auth.Config](cfg).FindUser = config.FindUser
	}}); err == nil || !strings.Contains(err.Error(), "write [copied]") {
		t.Fatalf("expected write [copied] error, got %v", err)
	}

	if _, err := origo.New(origo.Options[core.App]{
		Register: func(a *core.App) {
			a.Resolver("c", func(context.Context, needB) (A, core.NoErrors) { return A{}, nil })
			a.Resolver("c", func(context.Context, needA) (B, core.NoErrors) { return B{}, nil })
		},
	}); err == nil || !strings.Contains(err.Error(), "resolver cycle") {
		t.Fatalf("expected resolver cycle error, got %v", err)
	}
	_ = money.Money{}
}
