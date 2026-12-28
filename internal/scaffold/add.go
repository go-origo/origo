package scaffold

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Features are the values of origo add.
var Features = []string{"http", "cli", "mcp", "ws", "cron", "db", "sqlite", "grpc", "hash", "cache", "mail", "drive", "session", "queue", "auth"}

// channelEntry is the field of origo.Config a channel adds in config, as
// origo new writes it.
type channelEntry struct {
	key, entry string
	imports    []string
	next       string
}

var channelEntries = map[string]channelEntry{
	"http": {"HTTP", `HTTP: &web.Config{Addr: "127.0.0.1:8080", Docs: &web.DocsConfig{}}`, []string{"github.com/go-origo/origo/web"},
		"Add api := a.HTTP(\"/api\").Branch() to routes.Register and bind commands to HTTP with api.HTTP(\"POST /path\"): pages on other origins may call the paths under /api. Add HTTP_ADDR=127.0.0.1:8080 to .env.example."},
	"cli": {"CLI", `CLI: &cli.Config{}`, []string{"github.com/go-origo/origo/cli"},
		"Bind commands to the CLI in routes.Register with a.CLI(\"name\")."},
	"mcp": {"MCP", `MCP: &mcp.Config{}`, []string{"github.com/go-origo/origo/mcp"},
		"Bind commands to MCP in routes.Register with a.MCP(\"tool_name\"); the app serves it on stdio with \"<app> mcp\"."},
	"ws": {"WS", `WS: &ws.Config{}`, []string{"github.com/go-origo/origo/ws"},
		"Bind commands to WebSocket in routes.Register with a.WS(\"method\")."},
	"cron": {"Cron", `Cron: &cron.Config{}`, []string{"github.com/go-origo/origo/cron"},
		"Schedule commands in routes.Register with a.Cron(\"@every 1h\"), or write one with origo make:job."},
	"grpc": {"Channels", `Channels: []core.Channel{grpc.New(grpc.Config{Addr: "127.0.0.1:9090", Reflection: true})}`,
		[]string{"github.com/go-origo/origo/core", "github.com/go-origo/origo/grpc"},
		"Bind commands to gRPC in routes.Register with a.GRPC(\"pkg.v1.Service/Method\")."},
}

// NewAdd plans what adding features to an app laid out by origo new takes: the
// channels become fields of the origo.Config literal in config, through
// Registrations; db writes the migrations package; every feature prints what
// is left, such as the go get of a module. A feature the app already has is
// skipped and said so, so running it twice changes nothing.
func NewAdd(m Module, features []string) (*Plan, error) {
	if len(features) == 0 {
		return nil, fmt.Errorf("want a feature, some of %s", strings.Join(Features, ", "))
	}
	want := map[string]bool{}
	for _, f := range features {
		if !slices.Contains(Features, f) {
			return nil, fmt.Errorf("unknown feature %q, want some of %s", f, strings.Join(Features, ", "))
		}
		want[f] = true
	}
	// As origo new: WebSocket is served by the web server, migrate's commands
	// are CLI-only.
	if want["ws"] {
		want["http"] = true
	}
	if want["sqlite"] {
		delete(want, "db")
	}
	if want["db"] || want["sqlite"] {
		want["cli"] = true
	}
	cfgFile, cfgSrc, err := findAnchor(m.Root, "config", ConfigOrigo)
	if err != nil {
		return nil, fmt.Errorf("%w: origo add works in an app laid out by origo new", err)
	}
	keys, err := configKeys(cfgFile, cfgSrc)
	if err != nil {
		return nil, err
	}
	mod, err := os.ReadFile(filepath.Join(m.Root, "go.mod"))
	if err != nil {
		return nil, err
	}
	p := &Plan{}
	var next []string
	have := func(f, where string) { next = append(next, fmt.Sprintf("%s: already in %s.", f, where)) }
	for _, f := range Features {
		if !want[f] {
			continue
		}
		switch f {
		case "db", "sqlite":
			if err := addDB(m, p, &next, mod, f); err != nil {
				return nil, err
			}
			continue
		case "hash", "cache", "mail", "drive", "session", "queue", "auth":
			addModule(f, &next, mod)
			continue
		}
		c := channelEntries[f]
		if keys[c.key] {
			if f == "grpc" && !bytes.Contains(cfgSrc, []byte("grpc.New(")) {
				return nil, fmt.Errorf("%s already sets Channels: add grpc.New(grpc.Config{Addr: \"127.0.0.1:9090\"}) to it by hand", cfgFile)
			}
			have(f, cfgFile)
			continue
		}
		entry := c.entry
		if f == "mcp" && (keys["HTTP"] || want["http"]) {
			entry = `MCP: &mcp.Config{Path: "/mcp"}`
		}
		r := Registration{Dir: "config", Anchor: ConfigOrigo, Entry: entry}
		for _, im := range c.imports {
			r.Imports = append(r.Imports, Import{Path: im})
		}
		p.Registrations = append(p.Registrations, r)
		next = append(next, c.next)
		if f == "grpc" && !requires(mod, "github.com/go-origo/origo/grpc") {
			next = append(next, goGet(mod, "github.com/go-origo/origo/grpc"))
		}
	}
	p.Next = strings.Join(next, "\n") + "\n"
	p.After = p.Next
	return p, nil
}

// configKeys lists the fields the origo.Config literal of src sets.
func configKeys(name string, src []byte) (map[string]bool, error) {
	f, err := parser.ParseFile(token.NewFileSet(), name, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	keys := map[string]bool{}
	ast.Inspect(f, func(node ast.Node) bool {
		if lit := configLit(node); lit != nil {
			for _, el := range lit.Elts {
				if kv, ok := el.(*ast.KeyValueExpr); ok {
					if id, ok := kv.Key.(*ast.Ident); ok {
						keys[id.Name] = true
					}
				}
			}
		}
		return true
	})
	return keys, nil
}

// addDB writes the migrations package and prints how to wire the database in
// app and bootstrap, which hold code of the user's that add does not rewrite.
func addDB(m Module, p *Plan, next *[]string, mod []byte, feature string) error {
	const migrations = "database/migrations/migrations.go"
	switch _, err := os.Stat(filepath.Join(m.Root, filepath.FromSlash(migrations))); {
	case err == nil && feature == "sqlite" && !requires(mod, "github.com/go-origo/origo/database/sqlite"):
		*next = append(*next, "sqlite: the app already has a database, in "+migrations+": to move it to SQLite, change the driver in go.mod and bootstrap, and DATABASE_URL.")
		return nil
	case err == nil:
		*next = append(*next, feature+": already in "+migrations+".")
		return nil
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}
	body, err := render("new/migrations.go.tmpl", nil)
	if err != nil {
		return err
	}
	if err := p.Add(migrations, body); err != nil {
		return err
	}
	driver, url, fresh := "postgres", "postgres://localhost:5432/<app>", ""
	if feature == "sqlite" {
		driver, url, fresh = "sqlite", "sqlite://<app>.db", `, FreshSchema: "main"`
	}
	for _, dep := range []string{"github.com/go-origo/origo/database/migrate", "github.com/go-origo/origo/database/" + driver} {
		if !requires(mod, dep) {
			*next = append(*next, goGet(mod, dep))
		}
	}
	*next = append(*next, fmt.Sprintf(`%s: embed the migrate commands in app.App (app/app.go):

	migrate.Commands[App]

and in bootstrap.Options (bootstrap/bootstrap.go), importing
%q,
%q,
db %q and %q:

	App: app.App{Commands: migrate.New[app.App](migrate.Options{Migrations: migrations.All%s})},
	Configure: func(cfg *origo.Config, _ *origo.Env) {
		c := origo.Section[db.Config](cfg)
		c.Models = []db.Model{}
		if c.URL != "" {
			c.Drivers = []db.Driver{%s.Driver}
		}
	},

then add DATABASE_URL=%s to .env.example.`,
		feature, "github.com/go-origo/origo/database/migrate", "github.com/go-origo/origo/database/"+driver,
		"github.com/go-origo/origo/database", m.Path+"/database/migrations", fresh, driver, url))
	return nil
}

// addModule prints how to use hash, cache, mail, drive, session, queue or auth: importing the package registers
// the module, so a command that calls it is all the wiring most of them need.
func addModule(f string, next *[]string, mod []byte) {
	dep := "github.com/go-origo/origo/" + f
	if !requires(mod, dep) {
		*next = append(*next, goGet(mod, dep))
	}
	switch f {
	case "hash":
		*next = append(*next, `hash: call hash.Make(ctx, password) and hash.Check(ctx, password, hashed) from a command; HASH_* variables configure it.`)
	case "cache":
		*next = append(*next, `cache: call cache.Remember, cache.Put or cache.Get on the invocation ctx from a command; CACHE_DRIVER and CACHE_* variables configure it.`)
	case "mail":
		*next = append(*next, `mail: call mail.Send(ctx, msg) or mail.To(user).Send(ctx, mailable) from a command; MAIL_DRIVER, MAIL_URL and MAIL_* variables configure it. Resend and Amazon SES also need resend.Driver or ses.Driver in mail.Config.Drivers: see go doc github.com/go-origo/origo/mail.`)
	case "drive":
		*next = append(*next, `drive: call drive.Put, drive.Get or drive.Disk(name) on the invocation ctx from a command; DRIVE_DRIVER, DRIVE_ROOT and DRIVE_* variables configure it.`)
	case "queue":
		*next = append(*next, `queue: it needs the db feature. Add queue.New() to Channels in config, a migration with Run: queue.Migrate and NoTransaction: true, and queue.Console[App] embedded in the App type for queue:work, queue:stats, queue:failed, queue:retry and the other queue commands, then bind a command with a.Queue("emails.welcome") and dispatch it with queue.Job[Input]("emails.welcome").Dispatch(ctx, in); QUEUE_QUEUES and QUEUE_* variables configure it. See go doc github.com/go-origo/origo/queue.`)
	case "auth":
		*next = append(*next, `auth: it needs the db feature. Embed auth.Auth[App, models.User] in the App type (app/app.go), where models.User has the columns id, email, password and remember_token (nullable) and implements auth.Authenticatable. Then every command that clients reach takes the user with ext:"auth", or goes behind WithAuth or Public, or the app does not start. Log users in with auth.Attempt(ctx, email, password, remember) from a command served over HTTP; SESSION_* variables configure the session, HASH_* the password hashes, and remember needs HASH_KEY. See go doc github.com/go-origo/origo/auth.`)
	case "session":
		*next = append(*next, `session: call session.Put, session.Value or, after a login, session.SetUser on the invocation ctx from a command served over HTTP; SESSION_DRIVER and SESSION_* variables configure it. SESSION_DRIVER=database or redis also needs the Driver of origo/session/database or origo/session/redis in session.Config.Drivers: see go doc github.com/go-origo/origo/session.`)
	}
}

// goGet is how to require dep at the version of the origo module go.mod requires.
func goGet(mod []byte, dep string) string {
	if bytes.Contains(mod, []byte("github.com/go-origo/origo =>")) {
		return "go.mod replaces github.com/go-origo/origo: require and replace " + dep + " the same way, then run go mod tidy"
	}
	if v := requiredVersion(mod, "github.com/go-origo/origo"); v != "" {
		dep += "@" + v
	}
	return "go get " + dep
}

// requires reports whether go.mod requires dep.
func requires(mod []byte, dep string) bool {
	return requiredVersion(mod, dep) != ""
}

// requiredVersion is the version go.mod requires of dep, in a require block
// or line, or "".
func requiredVersion(mod []byte, dep string) string {
	for line := range strings.Lines(string(mod)) {
		fields := strings.Fields(strings.TrimPrefix(strings.TrimSpace(line), "require "))
		if len(fields) >= 2 && fields[0] == dep && strings.HasPrefix(fields[1], "v") {
			return fields[1]
		}
	}
	return ""
}
