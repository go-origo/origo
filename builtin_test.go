package origo

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/manifest"
	"github.com/go-origo/origo/mcp"
	"github.com/go-origo/origo/web"
)

type inspectService struct{}

type inspectIn struct {
	Title string `json:"title" validate:"required"`
	Token string `http:"header=X-Token" cli:"flag=token" mcp:"header=X-Token"`
}

type inspectOut struct {
	ID int `json:"id"`
}

type inspectTaken struct{ core.Conflict[inspectTaken] }

func (inspectTaken) Error() string { return "taken" }

func (*inspectService) Create(context.Context, inspectIn) (inspectOut, core.Err[inspectTaken]) {
	return inspectOut{}, nil
}

func (*inspectService) List(context.Context, core.NoInput) ([]inspectOut, core.NoErrors) {
	return nil, nil
}

func inspectOptions(cfg Config) Options[core.App] {
	svc := &inspectService{}
	return Options[core.App]{
		Config: cfg,
		Env:    NewEnv(map[string]string{"APP_NAME": "shop", "SECRET_TOKEN": "s3cr3t-value"}),
		Configure: func(_ *Config, env *Env) {
			_ = env.String("SECRET_TOKEN", "")
		},
		Register: func(a *core.App) {
			a.HTTP("POST /items").CLI("item create").MCP("item_create").WithHTTP(inspectAudit).Command(svc.Create)
			a.HTTP("GET /items").CLI("item list").Command(svc.List)
			a.HTTP("GET /health").Command(svc.List)
		},
	}
}

func inspectAudit(ctx context.Context, _ core.NoInput, next core.Next) core.NoErrors {
	return next(ctx)
}

func fullConfig() Config {
	return Config{Channels: []core.Channel{web.New(web.Config{}), cli.New(cli.Config{}), mcp.New(mcp.Config{})}}
}

func runBuiltin(t *testing.T, o Options[core.App], args ...string) (handled bool, code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	handled, code = Builtin(o, args, &out, &errOut)
	return handled, code, out.String(), errOut.String()
}

func TestBuiltinRouteList(t *testing.T) {
	_, code, out, errOut := runBuiltin(t, inspectOptions(fullConfig()), "route:list")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	for _, want := range []string{"inspectService.Create", "POST /items", "item create", "item_create", "inspectService.List#2", "GET /health"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	_, code, out, _ = runBuiltin(t, inspectOptions(fullConfig()), "route:list", "--channel=mcp")
	if code != 0 || !strings.Contains(out, "item_create") || strings.Contains(out, "GET /health") {
		t.Fatalf("--channel=mcp: exit %d:\n%s", code, out)
	}
	if _, code, _, _ = runBuiltin(t, inspectOptions(fullConfig()), "route:list", "--channel=smtp"); code != 2 {
		t.Fatalf("unknown channel: exit %d, want 2", code)
	}
}

func TestBuiltinRouteListMounts(t *testing.T) {
	cfg := fullConfig()
	o := inspectOptions(cfg)
	o.Configure = func(cfg *Config, _ *Env) {
		Section[web.Config](cfg).Mounts = []web.Mount{{Path: "/assets/", Handler: http.NotFoundHandler()}}
		Section[mountedConfig](cfg).Path = "/files/"
	}
	_, code, out, errOut := runBuiltin(t, o, "route:list", "--channel=http")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	for _, want := range []string{`(?m)^mount +http +/assets/ `, `(?m)^mount \(mountone\) +http +/files/ `} {
		if !regexp.MustCompile(want).MatchString(out) {
			t.Errorf("output lacks %s:\n%s", want, out)
		}
	}
	if _, _, out, _ = runBuiltin(t, o, "route:list", "--channel=mcp"); strings.Contains(out, "/files/") {
		t.Errorf("--channel=mcp shows the mounts:\n%s", out)
	}
	_, _, out, _ = runBuiltin(t, o, "route:list", "--json")
	m, err := manifest.Decode(strings.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Mounts) != 2 || *m.Mounts[0] != (manifest.Mount{Path: "/assets/"}) || *m.Mounts[1] != (manifest.Mount{Path: "/files/", Module: "mountone"}) {
		t.Errorf("mounts = %+v", m.Mounts)
	}
}

func TestBuiltinWithoutCLIChannel(t *testing.T) {
	o := inspectOptions(Config{Channels: []core.Channel{web.New(web.Config{})}})
	svc := &inspectService{}
	o.Register = func(a *core.App) {
		a.HTTP("POST /items").Command(svc.Create)
		a.HTTP("GET /items").Command(svc.List)
		a.HTTP("GET /health").Command(svc.List)
	}
	_, code, out, errOut := runBuiltin(t, o, "route:list", "--json")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	m, err := manifest.Decode(strings.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(m.Channels, []string{"http"}) || len(m.Commands) != 3 {
		t.Fatalf("channels %v, %d commands", m.Channels, len(m.Commands))
	}
}

func TestBuiltinManifestDeterministic(t *testing.T) {
	_, code, first, errOut := runBuiltin(t, inspectOptions(fullConfig()), "manifest:dump")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	_, _, second, _ := runBuiltin(t, inspectOptions(fullConfig()), "manifest:dump")
	if first != second {
		t.Fatal("two dumps of the same app differ")
	}
	if strings.Contains(first, "s3cr3t-value") {
		t.Fatal("the manifest contains an environment value")
	}
	m, err := manifest.Decode(strings.NewReader(first))
	if err != nil {
		t.Fatal(err)
	}
	var again bytes.Buffer
	if err := m.Encode(&again); err != nil {
		t.Fatal(err)
	}
	if again.String() != first {
		t.Fatal("decoding and encoding the manifest changes it")
	}
	if m.App.Name != "shop" {
		t.Fatalf("app name %q, want the APP_NAME value", m.App.Name)
	}
	create := m.Find("inspectService.Create")
	if len(create) != 1 {
		t.Fatalf("found %d commands", len(create))
	}
	c := create[0]
	if c.Bindings["mcp"].Address != "item_create" || c.Errors["http"][0].Code == "" {
		t.Fatalf("bindings %v, errors %v", c.Bindings, c.Errors)
	}
	if !slices.ContainsFunc(c.Inputs["http"].Outside, func(o manifest.Outside) bool { return o.Kind == "header" && o.Name == "X-Token" }) {
		t.Fatalf("http input %+v lacks the header", c.Inputs["http"])
	}
}

func TestDecodeRejectsOtherVersion(t *testing.T) {
	_, err := manifest.Decode(strings.NewReader(`{"schemaVersion":2}`))
	if err == nil || !strings.Contains(err.Error(), "manifest:dump") {
		t.Fatalf("err = %v, want an actionable rejection", err)
	}
}

func TestBuiltinRouteShow(t *testing.T) {
	o := inspectOptions(fullConfig())
	for _, ref := range []string{"inspectService.Create", "Create", "POST /items", "item create", "item_create"} {
		_, code, out, errOut := runBuiltin(t, o, "route:show", ref)
		if code != 0 || !strings.Contains(out, "inspectService.Create") || !strings.Contains(out, "title: string (required)") {
			t.Fatalf("route:show %q: exit %d: %s%s", ref, code, out, errOut)
		}
	}
	// Middleware shows on the views it wraps, with where it was attached.
	_, _, out, _ := runBuiltin(t, o, "route:show", "Create")
	if !strings.Contains(out, "  view (http):\n") || !strings.Contains(out, "    with:     origo.inspectAudit (http only)  builtin_test.go:") ||
		strings.Count(out, "inspectAudit") != 1 {
		t.Fatalf("middleware:\n%s", out)
	}
	_, code, out, _ := runBuiltin(t, o, "route:show", "Create", "--json", "--channel=mcp")
	var shown struct {
		Command manifest.Command            `json:"command"`
		Defs    map[string]*manifest.Schema `json:"$defs"`
	}
	if err := json.Unmarshal([]byte(out), &shown); code != 0 || err != nil || len(shown.Command.Bindings) != 1 || len(shown.Command.Inputs) != 1 || shown.Defs["inspectOut"] == nil {
		t.Fatalf("--json --channel=mcp: exit %d, err %v: %s", code, err, out)
	}
	_, _, again, _ := runBuiltin(t, o, "route:show", "Create", "--json", "--channel=mcp")
	if again != out {
		t.Fatal("route:show --json is not deterministic")
	}
	for _, args := range [][]string{{"Create", "--channel=cron"}, {"Create", "--json", "--channel=cron"}} {
		if _, code, _, errOut := runBuiltin(t, o, append([]string{"route:show"}, args...)...); code == 0 || !strings.Contains(errOut, "not bound to cron") {
			t.Fatalf("%v: exit %d: %s", args, code, errOut)
		}
	}
	if _, code, out, errOut := runBuiltin(t, o, "route:show", "origo.inspectService.List#2"); code != 0 || !strings.Contains(out, "GET /health") {
		t.Fatalf("short #2 ID: exit %d: %s%s", code, out, errOut)
	}
	if _, code, _, errOut := runBuiltin(t, o, "route:show", "List"); code != 2 || !strings.Contains(errOut, "origo.inspectService.List#2,") && !strings.Contains(errOut, "origo.inspectService.List#2\n") {
		t.Fatalf("ambiguous: exit %d: %s", code, errOut)
	}
	if _, code, _, _ := runBuiltin(t, o, "route:show", "Nope"); code == 0 {
		t.Fatal("unknown command succeeded")
	}
	if _, code, _, _ := runBuiltin(t, o, "route:show"); code != 2 {
		t.Fatalf("missing argument: exit %d, want 2", code)
	}
}

func TestBuiltinAbout(t *testing.T) {
	_, code, out, errOut := runBuiltin(t, inspectOptions(fullConfig()), "about")
	if code != 0 || !strings.Contains(out, "shop") || !strings.Contains(out, "http, cli, mcp") {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
}

func TestBuiltinAboutModules(t *testing.T) {
	o := inspectOptions(fullConfig())
	o.Env = NewEnv(map[string]string{"COUNTER_STEP": "3"})
	_, code, out, errOut := runBuiltin(t, o, "about")
	if code != 0 || !strings.Contains(out, "counter (step 3)") || !strings.Contains(out, "lifea, lifeb") {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
	_, _, out, _ = runBuiltin(t, o, "about", "--json")
	var got struct {
		ModuleInfo []moduleAbout `json:"moduleInfo"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	if i := slices.IndexFunc(got.ModuleInfo, func(m moduleAbout) bool { return m.Name == "counter" }); i < 0 || got.ModuleInfo[i].About != "step 3" {
		t.Fatalf("moduleInfo = %+v", got.ModuleInfo)
	}
	if !slices.IsSortedFunc(got.ModuleInfo, func(a, b moduleAbout) int { return strings.Compare(a.Name, b.Name) }) {
		t.Fatalf("moduleInfo is not sorted: %+v", got.ModuleInfo)
	}
}

func TestBuiltinAboutDescribesTheBuiltApp(t *testing.T) {
	o := inspectOptions(fullConfig())
	routes := o.Register
	o.Register = func(a *core.App) {
		routes(a)
		c, err := counterModule.Of(a)
		if err != nil {
			t.Fatal(err)
		}
		c.cfg.Step = 9 // as a channel that settles its module during Build
	}
	if _, _, out, errOut := runBuiltin(t, o, "about"); !strings.Contains(out, "counter (step 9)") {
		t.Fatalf("about = %s%s", out, errOut)
	}
}

func TestBuiltinIgnoresOtherCommands(t *testing.T) {
	for _, args := range [][]string{nil, {"item", "list"}, {"help"}} {
		if handled, _, _, _ := runBuiltin(t, inspectOptions(fullConfig()), args...); handled {
			t.Fatalf("%q was handled", args)
		}
	}
}

func TestBuiltinHelp(t *testing.T) {
	_, code, out, _ := runBuiltin(t, inspectOptions(fullConfig()), "route:list", "--help")
	if code != 0 || !strings.Contains(out, "-channel") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
}

func TestReservedCLICommand(t *testing.T) {
	o := Options[core.App]{
		Config:   Config{Channels: []core.Channel{cli.New(cli.Config{})}},
		Env:      NewEnv(nil),
		Register: func(a *core.App) { a.CLI("about").Command(greet) },
	}
	if _, err := New(o); err == nil || !strings.Contains(err.Error(), `"about" is reserved`) {
		t.Fatalf("err = %v, want the reserved name", err)
	}
}

func TestBuiltinStopsModules(t *testing.T) {
	log := &lifeLog{}
	o := lifeOptions(log, nil)
	o.Config = Config{Channels: []core.Channel{web.New(web.Config{})}}
	o.Register = func(a *core.App) { a.HTTP("GET /x").Command(greet) }
	if _, code, _, errOut := runBuiltin(t, o, "route:list"); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	want := []string{"start lifea", "start lifeb", "stop lifeb", "stop lifea"}
	if got := log.get(); !slices.Equal(got, want) {
		t.Fatalf("calls = %v, want %v", got, want)
	}

	log = &lifeLog{}
	o = lifeOptions(log, nil)
	o.Register = func(a *core.App) { a.HTTP("GET /x") } // unclosed chain fails Build
	if _, code, _, _ := runBuiltin(t, o, "route:list"); code == 0 {
		t.Fatal("route:list succeeded on an app that does not build")
	}
	if got := log.get(); !slices.Equal(got, want) {
		t.Fatalf("calls after a failed build = %v, want %v", got, want)
	}
}

// An app type that embeds extensions does not get AppValue promoted, so inspection
// must not depend on it.
func TestBuiltinAppWithExtensions(t *testing.T) {
	var out, errOut bytes.Buffer
	o := Options[checkedApp]{
		Config:   Config{Channels: []core.Channel{web.New(web.Config{})}},
		Env:      NewEnv(map[string]string{"APP_NAME": "extended"}),
		Register: func(a *checkedApp) { a.HTTP("GET /x").Command(greet) },
	}
	if _, code := Builtin(o, []string{"about"}, &out, &errOut); code != 0 || !strings.Contains(out.String(), "extended") {
		t.Fatalf("exit %d: %s%s", code, out.String(), errOut.String())
	}
}

func TestBuiltinListKeepsBindingIDs(t *testing.T) {
	o := Options[core.App]{
		Config: Config{Channels: []core.Channel{cli.New(cli.Config{})}},
		Env:    NewEnv(map[string]string{"APP_NAME": "\x1b]0;pwned\x07"}),
		Register: func(a *core.App) {
			a.CLI("a/b c").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, nil })
		},
	}
	if _, code, out, errOut := runBuiltin(t, o, "route:list"); code != 0 || !strings.Contains(out, "a/b c  ") {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
	if _, _, out, _ := runBuiltin(t, o, "about"); strings.ContainsAny(out, "\x1b\x07") {
		t.Fatalf("about wrote control characters: %q", out)
	}
}
