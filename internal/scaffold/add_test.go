package scaffold

import (
	"bytes"
	"encoding/base64"
	"flag"
	"fmt"
	"go/format"
	"go/scanner"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/internal/check"
)

var update = flag.Bool("update", false, "rewrite the golden files")

var addNow = time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)

// newApp writes an app of origo new, on the checkout, without building it. Without features
// it is the minimal one.
func newApp(t *testing.T, with ...string) (string, Module) {
	t.Helper()
	return newAppFrom(t, Project{Name: "demo", Module: "example.com/demo", Replace: repoRoot(t), With: with, Minimal: with == nil, Now: addNow})
}

func newAppFrom(t *testing.T, p Project) (string, Module) {
	t.Helper()
	plan, err := NewProject(p)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "demo")
	if err := plan.Write(dir); err != nil {
		t.Fatal(err)
	}
	require(t, dir, plan)
	return dir, Module{Root: dir, Path: "example.com/demo"}
}

// require adds the modules p fetches to go.mod, as go get does.
func require(t *testing.T, dir string, p *Plan) {
	t.Helper()
	mod := readFile(t, dir, "go.mod")
	for _, args := range p.Run {
		for _, arg := range args {
			if dep, version, ok := strings.Cut(strings.TrimPrefix(arg, "-require="), "@"); ok {
				mod += "\nrequire " + dep + " " + version + "\n"
			}
		}
	}
	writeTestFile(t, dir, "go.mod", mod)
}

// add writes what origo add would, without running its go commands.
func add(t *testing.T, m Module, features ...string) *Plan {
	t.Helper()
	p, err := NewAdd(m, features, addNow)
	if err != nil {
		t.Fatalf("add %v: %v", features, err)
	}
	if err := p.Write(m.Root); err != nil {
		t.Fatalf("add %v: %v", features, err)
	}
	require(t, m.Root, p)
	return p
}

func writeTestFile(t *testing.T, dir, name, body string) {
	t.Helper()
	name = filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(name), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// rewrite replaces old, which the file must have, with new.
func rewrite(t *testing.T, dir, name, old, new string) {
	t.Helper()
	src := readFile(t, dir, name)
	if !strings.Contains(src, old) {
		t.Fatalf("%s has no %q:\n%s", name, old, src)
	}
	writeTestFile(t, dir, name, strings.Replace(src, old, new, 1))
}

func TestNewAddRejects(t *testing.T) {
	_, m := newApp(t, "cli")
	_, lite := newApp(t, "cli", "sqlite")
	_, pg := newApp(t, "cli", "db")
	_, both := newApp(t, "cli", "db", "sqlite")
	for _, c := range []struct {
		m        Module
		features []string
		want     string
	}{
		{m, nil, "want a feature"},
		{m, []string{"smtp"}, `unknown feature "smtp"`},
		{Module{Root: t.TempDir()}, []string{"http"}, "laid out by origo new"},
		{lite, []string{"queue"}, "queue needs PostgreSQL, and this app is on SQLite"},
		{m, []string{"sqlite", "queue"}, "queue needs PostgreSQL"},
		{pg, []string{"sqlite"}, "already has a PostgreSQL database"},
		{both, []string{"queue"}, "queue needs PostgreSQL, and DATABASE_URL is SQLite: set it"},
		{m, []string{"broker/redis", "broker/postgres"}, "an app has one broker"},
	} {
		if _, err := NewAdd(c.m, c.features, addNow); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: %v, want %q", c.features, err, c.want)
		}
	}
	add(t, m, "broker/redis")
	if _, err := NewAdd(m, []string{"broker/postgres"}, addNow); err == nil || !strings.Contains(err.Error(), "one broker") {
		t.Errorf("a second broker: %v", err)
	}
}

var generatedKey = regexp.MustCompile(`(?m)^(\w+_KEY=)[A-Za-z0-9+/]{43}=$`)

// TestRecipes compares what each recipe does to an app with a CLI and HTTP to its golden
// file, and runs it again, which must change nothing.
func TestRecipes(t *testing.T) {
	for _, r := range Recipes {
		t.Run(r.Name, func(t *testing.T) {
			with := []string{"http", "cli"}
			switch r.Name {
			case "http":
				with = []string{"cli"}
			case "cli":
				with = []string{"http"}
			}
			_, m := newAppFrom(t, Project{Name: "demo", Module: "example.com/demo", Version: "v0.5.0", With: with})
			p := add(t, m, r.Name)
			if len(p.Manual) > 0 {
				t.Errorf("left by hand: %s", p.Manual)
			}
			var got strings.Builder
			p.Print(&got)
			for _, args := range p.Run {
				fmt.Fprintf(&got, "run go %s\n", strings.Join(args, " "))
			}
			fmt.Fprintf(&got, "\n%s", p.Next)
			for _, f := range p.sorted() {
				fmt.Fprintf(&got, "\n-- %s --\n%s", f.Path, generatedKey.ReplaceAll(f.Body, []byte("$1(generated)")))
			}
			for _, e := range p.Edits {
				fmt.Fprintf(&got, "\n-- %s --\n%s", e.Path, e.After)
			}
			golden := filepath.Join("testdata", "add", strings.ReplaceAll(r.Name, "/", "_")+".golden")
			if *update {
				if err := os.MkdirAll(filepath.Dir(golden), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(golden, []byte(got.String()), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(golden)
			if err != nil {
				t.Fatal(err)
			}
			if got.String() != strings.ReplaceAll(string(want), "\r\n", "\n") {
				t.Errorf("not %s; go test -run TestRecipes -update rewrites it. Got:\n%s", golden, &got)
			}
			nothing(t, m, r.Name)
		})
	}
}

// nothing checks that adding features again changes nothing.
func nothing(t *testing.T, m Module, features ...string) {
	t.Helper()
	p, err := NewAdd(m, features, addNow.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Files) > 0 || len(p.Edits) > 0 || len(p.Run) > 0 || len(p.Manual) > 0 {
		var plan strings.Builder
		p.Print(&plan)
		t.Errorf("%v again: %s%v %s", features, &plan, p.Run, p.Manual)
	}
	for _, f := range features {
		if !strings.Contains(p.Next, f+": already added.") {
			t.Errorf("%v again: %s", features, p.Next)
		}
	}
}

// tokens are the Go tokens of the files that recipes share, sorted.
func tokens(t *testing.T, m Module) []string {
	t.Helper()
	var out []string
	for _, name := range []string{"app/app.go", "bootstrap/bootstrap.go", "config/origo.go", "routes/routes.go", "database/migrations/migrations.go"} {
		if _, err := os.Stat(filepath.Join(m.Root, name)); err != nil {
			continue
		}
		src := []byte(readFile(t, m.Root, name))
		if formatted, err := format.Source(src); err != nil || !bytes.Equal(formatted, src) {
			t.Errorf("%s is not formatted: %v\n%s", name, err, src)
		}
		var s scanner.Scanner
		fset := token.NewFileSet()
		s.Init(fset.AddFile(name, -1, len(src)), src, nil, 0)
		for {
			_, tok, lit := s.Scan()
			if tok == token.EOF {
				break
			}
			// The time of a migration, and commas and semicolons, depend on the order.
			if tok != token.COMMA && tok != token.SEMICOLON {
				out = append(out, name+" "+tok.String()+" "+regexp.MustCompile(`\d{4}(_\d\d){2}_\d{6}`).ReplaceAllString(lit, "<time>"))
			}
		}
	}
	slices.Sort(out)
	return out
}

func TestRecipesInAnyOrder(t *testing.T) {
	for _, pair := range [][2]string{
		{"mail/resend", "mail/ses"}, {"mail", "mail/ses"}, {"cache/redis", "cache/database"}, {"session/redis", "session/database"},
		{"mail/resend", "drive/s3"}, {"cache/redis", "session/redis"}, {"grpc", "queue"}, {"auth", "queue"}, {"auth", "db"},
		{"auth", "session/database"}, {"ws", "cron"}, {"broker/redis", "db"}, {"broker/postgres", "mail/ses"}, {"queue", "session/database"},
	} {
		t.Run(pair[0]+","+pair[1], func(t *testing.T) {
			_, one := newApp(t, "http", "cli")
			add(t, one, pair[0])
			add(t, one, pair[1])
			_, two := newApp(t, "http", "cli")
			add(t, two, pair[1])
			add(t, two, pair[0])
			_, both := newApp(t, "http", "cli")
			add(t, both, pair[0], pair[1])
			if want := tokens(t, one); !slices.Equal(want, tokens(t, two)) || !slices.Equal(want, tokens(t, both)) {
				t.Errorf("the order matters:\n%s\n%s\n%s", readFile(t, one.Root, "bootstrap/bootstrap.go"),
					readFile(t, two.Root, "bootstrap/bootstrap.go"), readFile(t, both.Root, "bootstrap/bootstrap.go"))
			}
		})
	}
}

// TestAddEditedConfigure adds a driver where the user changed Configure.
func TestAddEditedConfigure(t *testing.T) {
	const mail, resend, ses = `"github.com/go-origo/origo/mail"`, `"github.com/go-origo/origo/mail/resend"`, `"github.com/go-origo/origo/mail/ses"`
	for name, c := range map[string]struct {
		imports, params, body string
		want                  string // in the file, or in Manual when it starts with !
	}{
		"empty":          {want: "origo.Section[mail.Config](cfg).Drivers = []mail.Driver{ses.Driver}"},
		"other settings": {body: "cfg.Description = env.String(\"ABOUT\", \"\")", params: "cfg *origo.Config, env *origo.Env", want: "[]mail.Driver{ses.Driver}"},
		"one driver":     {mail + "\n" + resend, "", "origo.Section[mail.Config](cfg).Drivers = []mail.Driver{resend.Driver}", "[]mail.Driver{resend.Driver, ses.Driver}"},
		"a variable": {mail + "\n" + resend, "", "m := origo.Section[mail.Config](cfg)\nm.From.Name = \"Demo\"\nm.Drivers = []mail.Driver{\n\tresend.Driver, // ours\n}",
			"\t\t\t\tresend.Driver, // ours\n\t\t\t\tses.Driver,\n"},
		"an alias":        {"m " + mail, "", "origo.Section[m.Config](cfg).Timeout = 0", "origo.Section[m.Config](cfg).Drivers = []m.Driver{ses.Driver}"},
		"there already":   {mail + "\namazon " + ses, "", "origo.Section[mail.Config](cfg).Drivers = []mail.Driver{amazon.Driver}", "[]mail.Driver{amazon.Driver}"},
		"a condition":     {mail + "\n" + resend, "", "if cfg.Env == \"local\" {\n\torigo.Section[mail.Config](cfg).Drivers = []mail.Driver{resend.Driver}\n}", "!in another way"},
		"a function":      {mail, "", "origo.Section[mail.Config](cfg).Drivers = drivers()", "!in another way"},
		"twice":           {mail + "\n" + resend, "", "m := origo.Section[mail.Config](cfg)\nm.Drivers = []mail.Driver{}\nm.Drivers = []mail.Driver{resend.Driver}", "!in another way"},
		"a whole config":  {mail + "\n" + resend, "", "*origo.Section[mail.Config](cfg) = mail.Config{Drivers: []mail.Driver{resend.Driver}}", "!in another way"},
		"an early return": {body: "if cfg.Env == \"local\" {\n\treturn\n}", want: "!returns early"},
		"a renamed cfg":   {params: "c *origo.Config, _ *origo.Env", want: "!named c, not cfg"},
		"a clash":         {imports: `ses "example.com/demo/hello"`, body: "_ = ses.Greet", want: "!ses already names"},
	} {
		t.Run(name, func(t *testing.T) {
			dir, m := newApp(t, "cli")
			params := c.params
			if params == "" {
				params = "cfg *origo.Config, _ *origo.Env"
			}
			rewrite(t, dir, "bootstrap/bootstrap.go", "Configure: func(cfg *origo.Config, _ *origo.Env) {", "Configure: func("+params+") {\n"+c.body)
			rewrite(t, dir, "bootstrap/bootstrap.go", "import (", "import (\n"+c.imports+"\n")
			before := readFile(t, dir, "bootstrap/bootstrap.go")
			p := add(t, m, "mail/ses")
			after := readFile(t, dir, "bootstrap/bootstrap.go")
			if want, ok := strings.CutPrefix(c.want, "!"); ok {
				if len(p.Manual) != 1 || !strings.Contains(p.Manual[0], want) || !strings.Contains(p.Manual[0], "\torigo.Section[mail.Config](cfg).Drivers = []mail.Driver{ses.Driver}\n") {
					t.Errorf("Manual lacks %q or the line: %s", want, p.Manual)
				}
				if strings.Contains(after, ".Driver{ses.Driver") || c.imports == "" && after != before && !strings.Contains(after, `_ "github.com/go-origo/origo/mail"`) {
					t.Errorf("bootstrap was changed:\n%s", after)
				}
				if !strings.Contains(readFile(t, dir, ".env.example"), "# MAIL_DRIVER=ses\n") {
					t.Error("the rest was not done")
				}
				return
			}
			if len(p.Manual) > 0 || !strings.Contains(after, c.want) {
				t.Errorf("%s\nno %q in:\n%s", p.Manual, c.want, after)
			}
			nothing(t, m, "mail/ses")
		})
	}
}

// httpAndCLI is how origo new lists the channels of an app with http and cli.
const httpAndCLI = `Channels: []core.Channel{
			web.New(web.Config{Addr: "127.0.0.1:8080", Health: "/up", Docs: &web.DocsConfig{}}),
			cli.New(cli.Config{}),
		},`

// An app that does not look like one of origo new gets what still fits, and the lines
// that do not.
func TestAddMissingAnchors(t *testing.T) {
	dir, m := newApp(t, "http", "cli")
	rewrite(t, dir, "app/app.go", "type App struct", "type Demo struct")
	rewrite(t, dir, "bootstrap/bootstrap.go", "Configure: func(", "Configure: configure(func(")
	rewrite(t, dir, "bootstrap/bootstrap.go", "Options() origo.Options[app.App] {", "Options() origo.Options[app.App] {\n\tconfigure := func(f func(*origo.Config, *origo.Env)) func(*origo.Config, *origo.Env) { return f }\n")
	rewrite(t, dir, "bootstrap/bootstrap.go", "\t\t},\n\t\tRoutes", "\t\t}),\n\t\tRoutes")
	rewrite(t, dir, "config/origo.go", httpAndCLI, "Channels: channels(),")
	rewrite(t, dir, "config/origo.go", "// Origo configures", "func channels() []core.Channel { return []core.Channel{web.New(web.Config{}), cli.New(cli.Config{})} }\n\n// Origo configures")
	p := add(t, m, "queue")
	for i, want := range []string{
		"app declares no struct App", "\tc := origo.Section[db.Config](cfg)\n", "Channels is not a []core.Channel{...} literal", "\tqueue.Console[App]\n",
	} {
		if len(p.Manual) != 4 || !strings.Contains(p.Manual[i], want) {
			t.Fatalf("Manual[%d] lacks %q: %s", i, want, p.Manual)
		}
	}
	if boot := readFile(t, dir, "bootstrap/bootstrap.go"); !strings.Contains(boot, "App: app.App{Migrations: migrate.New[app.App]") {
		t.Errorf("bootstrap.go:\n%s", boot)
	}
	if all := readFile(t, dir, "database/migrations/migrations.go"); !strings.Contains(all, "Run: createQueueTables, NoTransaction: true}") {
		t.Errorf("migrations.go:\n%s", all)
	}
}

// A second run repeats what the first left by hand, until the app has it in any form.
func TestAddByHandTwice(t *testing.T) {
	const configure = "Configure: func(cfg *origo.Config, _ *origo.Env) {"
	early := [2]string{configure, configure + "\n\t\t\tif cfg.Env == \"local\" {\n\t\t\t\treturn\n\t\t\t}\n"}
	named := [2]string{configure, "Configure: configure,\n\t\tRoutes: routes.Register,\n\t}\n}\n\nfunc unused() {\n\t_ = origo.Options[int]{\n\t\tConfigure: func(cfg *origo.Config, _ *origo.Env) {"}
	routes := [2]string{"func Register(a *app.App) {\n", "func Register(r *app.App) {\n\ta := r\n"}
	for name, c := range map[string]struct {
		features []string
		file     string
		change   [2]string
		manual   int
		done     [2]string // what does it by hand
	}{
		"routes": {[]string{"auth"}, "routes/routes.go", routes, 1, [2]string{"\ta := r\n", `	a := r
	guests := a.HTTP("/api").Public().Branch()
	guests.HTTP("POST /register").Command(accounts.Register)
	guests.HTTP("POST /login").Command(accounts.Login)
	a.WithAuth().HTTP("POST /api/logout").Command(accounts.Logout)
	a.HTTP("GET /api/me").Command(accounts.Me)
`}},
		"app": {[]string{"queue", "auth"}, "app/app.go", [2]string{"type App struct", "type App = Demo\n\ntype Demo struct"}, 3,
			[2]string{"core.Core[App]\n", "core.Core[App]\n\tMigrations\n\tqueue.Console[App]\n\tauth.Auth[App, models.User]\n"}},
		"a named Configure": {[]string{"sqlite", "auth", "broker/redis", "mail/resend"}, "bootstrap/bootstrap.go", named, 5, [2]string{"func unused() {", `func configure(cfg *origo.Config, env *origo.Env) {
	c := origo.Section[db.Config](cfg)
	c.Models = append(c.Models, model.Of[models.User]())
	c.Drivers = append(c.Drivers, sqlite.Driver)
	s, m := origo.Section[session.Config](cfg), origo.Section[mail.Config](cfg)
	s.Drivers, m.Drivers = append(s.Drivers, sessiondb.Driver), append(m.Drivers, resend.Driver)
	broker(cfg, env)
}

func unused() {`}},
		"an early return": {[]string{"broker/redis"}, "bootstrap/bootstrap.go", early, 1, [2]string{"if cfg.Env", "broker(cfg, env)\n\t\t\tif cfg.Env"}},
		"the channels":    {[]string{"grpc"}, "config/origo.go", [2]string{httpAndCLI, "Channels: channels(),"}, 1, [2]string{"// Origo", "func channels() []core.Channel { return []core.Channel{grpc.New(grpc.Config{})} }\n\n// Origo"}},
	} {
		t.Run(name, func(t *testing.T) {
			dir, m := newApp(t, "http", "cli")
			rewrite(t, dir, c.file, c.change[0], c.change[1])
			first := add(t, m, c.features...)
			if len(first.Manual) != c.manual {
				t.Fatalf("%d by hand, want %d: %s", len(first.Manual), c.manual, first.Manual)
			}
			again := add(t, m, c.features...)
			if !slices.Equal(again.Manual, first.Manual) {
				t.Errorf("the second run says %s\nnot %s", again.Manual, first.Manual)
			}
			if len(again.Files) > 0 || len(again.Edits) > 0 {
				var plan strings.Builder
				again.Print(&plan)
				t.Errorf("the second run changes something:\n%s", &plan)
			}
			if last := c.features[len(c.features)-1]; strings.Contains(again.Next, last+": already added") {
				t.Errorf("the second run says %s", again.Next)
			}
			rewrite(t, dir, c.file, c.done[0], c.done[1])
			imports := []string{"auth", "cache", "core", "grpc", "mail", "mail/resend", "queue", "session", "database/model", "database/sqlite"}
			var block strings.Builder
			for _, im := range imports {
				fmt.Fprintf(&block, "\t%q\n", origoPath+"/"+im)
			}
			fmt.Fprintf(&block, "\tdb %q\n\tsessiondb %q\n\t%q\n\t%q\n", origoPath+"/database", origoPath+"/session/database", m.Path+"/models", m.Path+"/accounts")
			rewrite(t, dir, c.file, "import (\n", "import (\n"+block.String())
			nothing(t, m, c.features...)
		})
	}

	t.Run("migrations", func(t *testing.T) {
		dir, m := newApp(t, "http", "db")
		rewrite(t, dir, "database/migrations/migrations.go", "var All = []migrate.Migration{}", "var All = list()\n\nfunc list() []migrate.Migration { return nil }")
		first := add(t, m, "queue")
		if len(first.Manual) != 1 || !strings.Contains(first.Manual[0], `{Name: "2026_12_28_090000_create_queue_tables", Run: createQueueTables, NoTransaction: true},`) {
			t.Fatalf("Manual: %s", first.Manual)
		}
		if again := add(t, m, "queue"); !slices.Equal(again.Manual, first.Manual) || len(again.Files) > 0 {
			t.Errorf("the second run says %s", again.Manual)
		}
		rewrite(t, dir, "database/migrations/migrations.go", "return nil", `return []migrate.Migration{{Name: "2026_12_28_090000_create_queue_tables", Run: createQueueTables, NoTransaction: true}}`)
		nothing(t, m, "queue")
	})
	t.Run("on SQLite", func(t *testing.T) {
		dir, m := newApp(t, "http", "cli")
		rewrite(t, dir, "bootstrap/bootstrap.go", named[0], named[1])
		add(t, m, "sqlite")
		p := add(t, m, "auth", "mail/resend")
		if s := strings.Join(p.Manual, "\n"); !strings.Contains(s, "c.Drivers = []db.Driver{sqlite.Driver}") || strings.Contains(s+fmt.Sprint(p.Run), "postgres") {
			t.Errorf("Manual: %s\n%v", s, p.Run)
		}
		if _, err := NewAdd(m, []string{"queue"}, addNow); err == nil || !strings.Contains(err.Error(), "this app is on SQLite") {
			t.Errorf("queue: %v", err)
		}
	})
}

// DATABASE_URL says which of its two drivers an app is on.
func TestAddTwoDrivers(t *testing.T) {
	dir, m := newApp(t, Preset...)
	nothing(t, m, slices.DeleteFunc(slices.Clone(Preset), func(f string) bool { return f == "db" })...)
	rewrite(t, dir, ".env", "DATABASE_URL=sqlite://storage/app.db", "DATABASE_URL=postgres://localhost/demo")
	if p := add(t, m, "queue"); len(p.Manual) > 0 || !strings.Contains(readFile(t, dir, "config/origo.go"), "queue.New()") {
		t.Errorf("queue: %s", p.Manual)
	}
}

// A line in a comment is not there.
func TestAddCommentedOut(t *testing.T) {
	dir, m := newApp(t, "http", "db")
	rewrite(t, dir, "bootstrap/bootstrap.go", "c.Models = []db.Model{}", "c.Models = []db.Model{}\n// c.Models = append(c.Models, model.Of[models.User]())\n/* broker(cfg, env) */")
	rewrite(t, dir, "routes/routes.go", "Command(hello.Greet)\n", "Command(hello.Greet)\n// api.Public().HTTP(\"POST /login\").Command(accounts.Login)\n")
	p := add(t, m, "auth", "broker/redis")
	boot := readFile(t, dir, "bootstrap/bootstrap.go")
	if len(p.Manual) > 0 || !strings.Contains(boot, "\t\t\t\tmodel.Of[models.User](),\n") || !strings.Contains(boot, "\n\t\t\tbroker(cfg, env)\n") {
		t.Errorf("%s\nbootstrap.go:\n%s", p.Manual, boot)
	}
	if !strings.Contains(readFile(t, dir, "routes/routes.go"), "\n\t\tCommand(accounts.Login)\n") {
		t.Error("the login is not registered")
	}
	nothing(t, m, "auth", "broker/redis")
}

// In a module of one word, the default of origo new, the imports of the app stay together.
func TestAddShortModule(t *testing.T) {
	dir, _ := newAppFrom(t, Project{Name: "shop", Module: "shop", Replace: repoRoot(t), With: []string{"http", "cli"}})
	add(t, Module{Root: dir, Path: "shop"}, "auth")
	want := "\n\n\t\"shop/app\"\n\t\"shop/config\"\n\t\"shop/database/migrations\"\n\t\"shop/models\"\n\t\"shop/routes\"\n)"
	if boot := readFile(t, dir, "bootstrap/bootstrap.go"); !strings.Contains(boot, want) {
		t.Errorf("bootstrap.go:\n%s", boot)
	}
}

func TestAddEnv(t *testing.T) {
	key := regexp.MustCompile(`(?m)^HASH_KEY=(.*)$`)
	secret := func(t *testing.T, dir string) string {
		t.Helper()
		m := key.FindStringSubmatch(readFile(t, dir, ".env"))
		if m == nil {
			t.Fatalf(".env:\n%s", readFile(t, dir, ".env"))
		}
		if b, err := base64.StdEncoding.DecodeString(m[1]); err != nil || len(b) != 32 {
			t.Errorf("HASH_KEY is %d bytes, %v", len(b), err)
		}
		return m[1]
	}
	hidden := func(t *testing.T, p *Plan, secret string) {
		t.Helper()
		var out strings.Builder
		p.Print(&out)
		if s := out.String() + p.Next + strings.Join(p.Manual, ""); strings.Contains(s, secret) {
			t.Errorf("the key is printed:\n%s", s)
		}
	}

	t.Run("new", func(t *testing.T) {
		dir, m := newApp(t, "http")
		p := add(t, m, "hash")
		hidden(t, p, secret(t, dir))
		if info, err := os.Stat(filepath.Join(dir, ".env")); err != nil || info.Mode().Perm()&0o077 != 0 {
			t.Errorf(".env: %v %v", info.Mode(), err)
		}
		if strings.Contains(readFile(t, dir, ".env.example"), secret(t, dir)) || !strings.Contains(readFile(t, dir, ".env"), "HTTP_ADDR=") {
			t.Error(".env is not the example with a key")
		}
	})
	t.Run("existing", func(t *testing.T) {
		dir, m := newApp(t, "http")
		writeTestFile(t, dir, ".gitignore", "/demo") // no newline, no .env
		writeTestFile(t, dir, ".env", "HASH_KEY=\nexport SESSION_DRIVER = file\n# CACHE_DRIVER=redis\nOTHER=1")
		p := add(t, m, "hash", "session", "cache", "mail")
		k := secret(t, dir)
		hidden(t, p, k)
		if got, want := readFile(t, dir, ".env"), "HASH_KEY="+k+"\nexport SESSION_DRIVER = file\n# CACHE_DRIVER=redis\nOTHER=1\nMAIL_DRIVER=log\nMAIL_FROM_ADDRESS=hello@example.com\n"; got != want {
			t.Errorf(".env = %q, want %q", got, want)
		}
		if got := readFile(t, dir, ".gitignore"); got != "/demo\n.env\n" {
			t.Errorf(".gitignore = %q", got)
		}
		add(t, m, "auth")
		if secret(t, dir) != k {
			t.Error("the key was replaced")
		}
	})
	t.Run("a quoted empty key", func(t *testing.T) {
		for _, empty := range []string{`""`, "''", `"" `} {
			dir, m := newApp(t, "http")
			writeTestFile(t, dir, ".env", "HASH_KEY="+empty+"\nOTHER=1\n")
			add(t, m, "hash")
			secret(t, dir)
		}
	})
	t.Run("a key from before", func(t *testing.T) {
		dir, m := newApp(t, "http")
		add(t, m, "hash")
		if err := os.Remove(filepath.Join(dir, ".env")); err != nil { // as in a new clone
			t.Fatal(err)
		}
		add(t, m, "cache")
		secret(t, dir)
	})
	t.Run("sessions", func(t *testing.T) {
		dir, m := newApp(t, "http", "cli")
		add(t, m, "session")
		if env := readFile(t, dir, ".env"); !strings.Contains(env, "\nSESSION_DRIVER=memory\n") {
			t.Errorf(".env:\n%s", env)
		}
		// auth brings a table for them, so a restart no longer logs anybody out.
		var out strings.Builder
		add(t, m, "auth").Print(&out)
		if !strings.Contains(out.String(), "SESSION_DRIVER=database, was memory") {
			t.Errorf("the output does not tell:\n%s", out.String())
		}
		for _, name := range []string{".env", ".env.example"} {
			if env := readFile(t, dir, name); !strings.Contains(env, "\nSESSION_DRIVER=database\n") || strings.Contains(env, "memory") {
				t.Errorf("%s:\n%s", name, env)
			}
		}
		// Who goes back to memory stays there.
		writeTestFile(t, dir, ".env", "SESSION_DRIVER=memory\n")
		add(t, m, "auth")
		if env := readFile(t, dir, ".env"); !strings.Contains(env, "SESSION_DRIVER=memory\n") {
			t.Errorf(".env:\n%s", env)
		}
		dir, m = newApp(t, "http", "cli")
		add(t, m, "auth")
		if env := readFile(t, dir, ".env"); !strings.Contains(env, "\nSESSION_DRIVER=database\n") {
			t.Errorf(".env:\n%s", env)
		}
	})
	t.Run("a link", func(t *testing.T) {
		dir, m := newApp(t, "http")
		if err := os.Symlink(filepath.Join(t.TempDir(), "env"), filepath.Join(dir, ".env")); err != nil {
			t.Skip(err)
		}
		if p := add(t, m, "hash"); len(p.Manual) != 1 || !strings.Contains(p.Manual[0], "HASH_KEY") {
			t.Errorf("Manual: %s", p.Manual)
		}
	})
}

func TestAddDocker(t *testing.T) {
	dir, m := newApp(t, "cli", "sqlite")
	writeTestFile(t, dir, "Dockerfile", "FROM scratch\n")
	p := add(t, m, "docker")
	if got := readFile(t, dir, "Dockerfile"); got != "FROM scratch\n" {
		t.Errorf("the Dockerfile was overwritten:\n%s", got)
	}
	if got := readFile(t, dir, ".dockerignore"); got != ".env*\n.git\nstorage\ndemo.db*\n" {
		t.Errorf(".dockerignore:\n%s", got)
	}
	// The database file outlives its container, for the release step and for the app.
	for _, command := range []string{"--rm -v demo-data:/home/nonroot --env-file .env.production demo migrate --yes", "-v demo-data:/home/nonroot --env-file .env.production demo\n"} {
		if !strings.Contains(p.Next, "\tdocker run "+command) {
			t.Errorf("Next lacks %q: %s", command, p.Next)
		}
	}
	if strings.Contains(p.Next, "queue") {
		t.Errorf("Next has the queue, which needs PostgreSQL: %s", p.Next)
	}
	nothing(t, m, "docker")

	// Without HTTP there is no port.
	dir, m = newApp(t, "cli")
	p = add(t, m, "docker")
	if got := readFile(t, dir, "Dockerfile"); strings.Contains(got, "PORT") || strings.Contains(got, "EXPOSE") || !strings.Contains(got, "\nENV APP_ENV=production\nENTRYPOINT [\"/app\"]\n") {
		t.Errorf("Dockerfile:\n%s", got)
	}
	if strings.Contains(p.Next, "8080") || strings.Contains(p.Next, "Health") || strings.Contains(p.Next, "HTTP_ADDR") || strings.Contains(p.Next, "/home/nonroot") {
		t.Errorf("Next: %s", p.Next)
	}
}

func TestAddAuth(t *testing.T) {
	t.Run("users of its own", func(t *testing.T) {
		dir, m := newApp(t, "http", "cli")
		writeTestFile(t, dir, "models/user.go", "package models\n\ntype User struct{ ID int64 }\n")
		before := snapshot(t, dir)
		if _, err := NewAdd(m, []string{"auth"}, addNow); err == nil || !strings.Contains(err.Error(), "models already declares User") || !strings.Contains(err.Error(), "auth.Auth[App, models.User]") {
			t.Errorf("err = %v", err)
		}
		samePaths(t, before, snapshot(t, dir))
	})
	t.Run("other commands", func(t *testing.T) {
		dir, m := newApp(t, "http", "cli")
		rewrite(t, dir, "routes/routes.go", "Command(hello.Greet)\n", `Command(hello.Greet)
	open := a.Public().HTTP("/open").Branch()
	open.HTTP("GET /a").Command(hello.A)
	api.HTTP("GET /b").Command(hello.B)
	a.CLI("c").Command(hello.C)
	d := a.MCP("d").Stream(hello.D)
	_ = d
`)
		p := add(t, m, "auth")
		if len(p.Manual) != 1 || !strings.Contains(p.Manual[0], "may call hello.B, hello.D, so") {
			t.Errorf("Manual: %s", p.Manual)
		}
		if routes := readFile(t, dir, "routes/routes.go"); !strings.Contains(routes, `api.Public().HTTP("POST /hello").CLI("hello").`) || strings.Count(routes, "Public()") != 4 {
			t.Errorf("routes.go:\n%s", routes)
		}
	})
	t.Run("the app changed since", func(t *testing.T) {
		dir, m := newApp(t, "http", "cli")
		add(t, m, "auth")
		// Registration is closed, the files have other names and a command takes the user.
		accounts := readFile(t, dir, "accounts/accounts.go")
		writeTestFile(t, dir, "accounts/login.go", accounts)
		for _, name := range []string{"accounts/accounts.go", "accounts/accounts_test.go"} {
			if err := os.Remove(filepath.Join(dir, name)); err != nil {
				t.Fatal(err)
			}
		}
		routes := readFile(t, dir, "routes/routes.go")
		from, to := strings.Index(routes, `	api.Public().With(accounts.LimitRegister).HTTP("POST /register")`), strings.Index(routes, `	api.Public().HTTP("POST /login")`)
		writeTestFile(t, dir, "routes/routes.go", routes[:from]+"	api.HTTP(\"GET /mine\").Command(hello.Mine)\n"+routes[to:])
		writeTestFile(t, dir, "hello/mine.go", "package hello\n\ntype MineInput struct {\n\tUser *models.User `ext:\"auth\"`\n}\n\nfunc Mine(_ context.Context, in MineInput) (string, core.NoErrors) { return \"\", nil }\n")
		nothing(t, m, "auth")

		rewrite(t, dir, "hello/mine.go", "MineInput)", "core.NoInput)")
		if p := add(t, m, "auth"); len(p.Manual) != 1 || !strings.Contains(p.Manual[0], "may call hello.Mine, so") {
			t.Errorf("Manual: %s", p.Manual)
		}
	})
	t.Run("the first HTTP commands", func(t *testing.T) {
		dir, m := newApp(t, "cli")
		p := add(t, m, "auth")
		if routes := readFile(t, dir, "routes/routes.go"); len(p.Manual) > 0 || !strings.Contains(routes, "\tapi := a.HTTP(\"/api\").Branch()\n\tapi.Public().With(accounts.LimitRegister).HTTP(\"POST /register\").") {
			t.Errorf("%s\nroutes.go:\n%s", p.Manual, routes)
		}
	})
	t.Run("without a group", func(t *testing.T) {
		dir, m := newApp(t, "http")
		rewrite(t, dir, "routes/routes.go", `api := a.HTTP("/api").Branch()`, "")
		rewrite(t, dir, "routes/routes.go", "api.HTTP(", "a.HTTP(")
		p := add(t, m, "auth")
		if routes := readFile(t, dir, "routes/routes.go"); len(p.Manual) > 0 || !strings.Contains(routes, `a.Public().With(accounts.LimitRegister).HTTP("POST /register").`) ||
			!strings.Contains(readFile(t, dir, "accounts/accounts_test.go"), `c.HTTP("GET /me")`) {
			t.Errorf("%s\nroutes.go:\n%s", p.Manual, routes)
		}
	})
	t.Run("an app older than app.Migrations", func(t *testing.T) {
		dir, m := newApp(t, "http", "db")
		if err := os.Remove(filepath.Join(dir, "app", "migrations.go")); err != nil {
			t.Fatal(err)
		}
		rewrite(t, dir, "app/app.go", "\tMigrations\n", "\tmigrate.Commands[App]\n")
		rewrite(t, dir, "bootstrap/bootstrap.go", "app.App{Migrations:", "app.App{Commands:")
		nothing(t, m, "db")
		p := add(t, m, "auth")
		if len(p.Manual) != 1 || !strings.Contains(p.Manual[0], "type Migrations = migrate.Commands[App]") {
			t.Errorf("Manual: %s", p.Manual)
		}
	})
}

func TestRequiredVersion(t *testing.T) {
	mod := []byte("module x\n\nrequire github.com/go-origo/origo/grpc v0.4.0\n\nrequire (\n\tgithub.com/go-origo/origo v0.4.1 // indirect\n)\n")
	if v := requiredVersion(mod, "github.com/go-origo/origo"); v != "v0.4.1" {
		t.Errorf("root: %q", v)
	}
	if v := requiredVersion(mod, "github.com/go-origo/origo/grpc"); v != "v0.4.0" {
		t.Errorf("grpc: %q", v)
	}
}

// TestFetchReplaced requires the modules of a checkout, and those they require.
func TestFetchReplaced(t *testing.T) {
	checkout := t.TempDir()
	writeTestFile(t, checkout, "auth/go.mod", "module github.com/go-origo/origo/auth\n\nrequire (\n\tgithub.com/go-origo/origo v0.5.0\n\tgithub.com/go-origo/origo/hash v0.5.0\n)\n")
	for _, c := range []struct{ mod, dir, want string }{
		{"replace github.com/go-origo/origo => " + checkout, "", checkout},
		{"replace (\n\tgithub.com/go-origo/origo v0.5.0 => \"" + checkout + "/\"\n)", "", checkout},
	} {
		a := &adder{mod: []byte("module x\n\n" + c.mod + "\n"), m: Module{Root: t.TempDir()}}
		const auth, hash = "github.com/go-origo/origo/auth", "github.com/go-origo/origo/hash"
		want := []string{"mod", "edit", "-require=" + auth + "@v0.0.0", "-replace=" + auth + "=" + c.want + "/auth", "-require=" + hash + "@v0.0.0", "-replace=" + hash + "=" + c.want + "/hash"}
		if got := a.fetch([]string{auth}); !slices.Equal(got, want) {
			t.Errorf("%s:\n got %v\nwant %v", c.mod, got, want)
		}
	}
}

// install runs the go commands of p, as origo add does.
func install(t *testing.T, dir string, p *Plan) {
	t.Helper()
	for _, args := range p.Run {
		goCmd(t, dir, args...)
	}
}

// builds vets, tests and checks the app in dir, and returns the output of its tests.
func builds(t *testing.T, dir string) string {
	t.Helper()
	goCmd(t, dir, "vet", "./...")
	out := goCmd(t, dir, "test", "-count=1", "-v", "./...")
	diags, err := check.Analyze(t.Context(), dir, "./...")
	if err != nil || len(diags) > 0 {
		t.Fatalf("origo check: %v %v", diags, err)
	}
	return out
}

// bootstrapTest builds the whole app of bootstrap.Options.
const bootstrapTest = `package bootstrap_test

import (
	"testing"

	"github.com/go-origo/origo"
	origotest "github.com/go-origo/origo/testing"

	"example.com/demo/bootstrap"
)

func TestOptions(t *testing.T) {
	opts := bootstrap.Options()
	opts.Env = origo.NewEnv(map[string]string{%s})
	c := origotest.New(t, opts)
	c.CLI("hello", "--name", "Ada").OK().JSON("message", "Hello, Ada!")
	c.HTTP("GET /up").OK()
}
`

// TestAddBuilds adds features to new apps the way origo add does, then builds and tests
// them. The drivers are only selected, never called.
func TestAddBuilds(t *testing.T) {
	if testing.Short() {
		t.Skip("builds generated projects")
	}
	dsn := os.Getenv("ORIGO_TEST_POSTGRES_DSN")
	for name, c := range map[string]struct {
		with []string
		adds [][]string
		env  string
		deps bool
		run  bool // the accounts test needs no server
	}{
		"channels": {[]string{"cli"}, [][]string{{"http", "mcp", "ws", "cron"}}, "", false, false},
		"modules":  {nil, [][]string{{"mail/resend", "drive", "session"}, {"cache"}}, `"MAIL_DRIVER": "resend", "MAIL_URL": "resend://re_test", "DRIVE_DRIVER": "local", "DRIVE_ROOT": t.TempDir()`, false, false},
		"sqlite": {nil, [][]string{{"sqlite", "auth"}, {"mail/ses", "session/database", "session/redis", "cache/redis", "cache/database", "drive/s3", "broker/redis", "grpc"}},
			`"SESSION_DRIVER": "database", "CACHE_DRIVER": "redis", "CACHE_URL": "redis://localhost:6379/0", "DATABASE_URL": "sqlite://:memory:"`, true, true},
		"postgres": {nil, [][]string{{"auth"}, {"queue", "cache/database", "session/database", "broker/postgres"}}, `"CACHE_DRIVER": "database", "CACHE_URL": "cache"`, true, dsn != ""},
	} {
		t.Run(name, func(t *testing.T) {
			if c.deps {
				needsDeps(t, []string{"db"})
			}
			t.Setenv("DATABASE_URL", dsn)
			if dsn == "" { // set but empty is an error
				_ = os.Unsetenv("DATABASE_URL")
			}
			dir, m := newApp(t, c.with...)
			for _, features := range c.adds {
				p, err := NewAdd(m, features, addNow)
				if err != nil {
					t.Fatal(err)
				}
				if len(p.Manual) > 0 {
					t.Fatalf("left by hand: %s", p.Manual)
				}
				if err := p.Write(dir); err != nil {
					t.Fatal(err)
				}
				install(t, dir, p)
				nothing(t, m, features...)
			}
			writeTestFile(t, dir, "bootstrap/bootstrap_test.go", fmt.Sprintf(bootstrapTest, c.env))
			out := builds(t, dir)
			if !strings.Contains(out, "--- PASS: TestOptions") || c.run && !strings.Contains(out, "--- PASS: TestAccounts") {
				t.Errorf("the tests did not run:\n%s", out)
			}
		})
	}
}

// TestAddAndMakeTestBuild adds channels to a new CLI app, writes a command and
// a stream command, generates their tests with make:test, and runs them.
func TestAddAndMakeTestBuild(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a generated project")
	}
	dir, m := newApp(t, "cli")
	add(t, m, "http", "mcp", "ws", "cron")
	p, err := NewCommand(m, MakeCommand{Ref: "todos.Complete"})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Write(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "todos", "complete_test.go")); err != nil {
		t.Fatal(err)
	}
	stream := "package todos\n\nimport (\n\t\"context\"\n\n\t\"github.com/go-origo/origo/core\"\n)\n\n" +
		"// Count counts to three.\nfunc Count(_ context.Context, _ core.NoInput, s *core.Stream[int]) core.NoErrors {\n" +
		"\tfor i := range 3 {\n\t\tif err := s.Send(i); err != nil {\n\t\t\treturn nil\n\t\t}\n\t}\n\treturn nil\n}\n"
	if err := os.WriteFile(filepath.Join(dir, "todos", "count.go"), []byte(stream), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, mt := range []MakeTest{{Ref: "todos.Complete"}, {Ref: "todos.Count", Channels: []string{"http", "cli"}}} {
		p, err := NewTest(m, mt)
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Write(dir); err != nil {
			t.Fatal(err)
		}
	}
	goCmd(t, dir, "mod", "tidy")
	goCmd(t, dir, "vet", "./...")
	goCmd(t, dir, "test", "-count=1", "./...")
}
