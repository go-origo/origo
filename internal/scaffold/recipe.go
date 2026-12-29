package scaffold

import (
	"crypto/rand"
	"encoding/base64"
	"path"
	"strings"
)

const origoPath = "github.com/go-origo/origo"

// Recipe is what origo new adds to the app for one feature or driver. The entries, paths and
// examples are text/template sources that see a projectData.
type Recipe struct {
	Name string
	// Needs lists the recipes this one builds on, which come before it in Recipes.
	Needs []string
	// Modules are the module paths go get adds, relative to origo's.
	Modules []string
	Files   []Template
	Edits   []Registration
	// Migrations are listed in the app's migrations.All, each in a file of its own.
	Migrations []MakeMigration
	Env        []EnvVar
	// Ignore are lines of .gitignore.
	Ignore []string
}

// Template is a file a recipe creates.
type Template struct {
	Path string // relative to the module root
	Name string // of the template, in templates/
}

// storageIgnore keeps what the app writes to storage out of the repository, and the
// directory in it.
var storageIgnore = Template{Path: "storage/.gitignore", Name: "new/storage.gitignore.tmpl"}

// testsFile starts the app for its tests, in an app with a database.
const testsFile = "tests/tests.go"

// EnvVar is a variable a recipe documents in .env.example and sets in .env.
type EnvVar struct {
	Name, Example, Comment string
	// Optional variables are written commented out, and only to .env.example: they select
	// a driver that needs a server or an account.
	Optional bool
	// Generate makes the value for .env, such as a key. It is never printed.
	Generate func() string
}

// Recipes are the values of origo new --with, each after those it needs. A new feature or
// driver is a new entry. The templates of new/ write the channels and the database, which
// are here for what they need.
var Recipes = []Recipe{
	{Name: "http"},
	{Name: "cli"},
	{Name: "mcp"},
	{Name: "ws", Needs: []string{"http"}},
	{Name: "cron"},
	{Name: "db", Needs: []string{"cli"}},
	{Name: "sqlite", Needs: []string{"cli"}},
	{Name: "grpc", Edits: []Registration{{
		Dir: "app", Anchor: AppFields, Entry: "grpc.Services[App]", Imports: []Import{{Path: origoPath + "/grpc"}},
	}}},
	{
		Name:    "hash",
		Modules: []string{"hash"},
		Edits:   []Registration{linked("hash", "auth")},
		Env: []EnvVar{{
			Name: "HASH_KEY", Generate: randomKey,
			Comment: "Encrypts values and remember cookies: openssl rand -base64 32 makes one.",
		}},
	},
	{
		Name:    "cache",
		Modules: []string{"cache"},
		Edits:   []Registration{linked("cache")},
		Env:     []EnvVar{{Name: "CACHE_DRIVER", Example: "memory"}},
	},
	{
		Name:    "mail",
		Modules: []string{"mail"},
		Edits:   []Registration{linked("mail")},
		Env: []EnvVar{
			{Name: "MAIL_DRIVER", Example: "log", Comment: "log writes the messages to the log instead of sending them."},
			{Name: "MAIL_FROM_ADDRESS", Example: "hello@example.com"},
		},
	},
	{
		Name:    "drive",
		Modules: []string{"drive"},
		Files:   []Template{storageIgnore},
		Edits:   []Registration{linked("drive")},
		Env: []EnvVar{
			{Name: "DRIVE_DRIVER", Example: "local"},
			{Name: "DRIVE_ROOT", Example: "storage/app"},
			{Name: "DRIVE_SIGNING_KEY", Generate: randomKey, Comment: "Signs temporary URLs: openssl rand -base64 32 makes one."},
		},
	},
	{
		Name:    "session",
		Needs:   []string{"http"},
		Modules: []string{"session"},
		Edits:   []Registration{linked("session", "auth")},
		Env: []EnvVar{{
			Name: "SESSION_DRIVER", Example: "{{if .Auth}}database{{else}}memory{{end}}",
			Comment: "{{if .Auth}}database keeps the sessions in a table{{else}}memory ends the sessions when the app restarts{{end}}.",
		}},
	},
	{
		Name:    "queue",
		Needs:   []string{"db"},
		Modules: []string{"queue"},
		Edits: []Registration{
			channel(`queue.New()`, "queue"),
			{
				Dir: "app", Anchor: AppFields, Entry: "queue.Queue[App]",
				Imports: []Import{{Path: origoPath + "/queue"}},
			},
		},
		Migrations: []MakeMigration{{
			Name: "create_queue_tables", call: "queue.Migrate(ctx)", noTransaction: true,
			doc: "creates the tables of origo/queue", imports: []Import{{Path: origoPath + "/queue"}},
		}},
	},

	driver("mail/resend", "mail",
		EnvVar{Name: "MAIL_DRIVER", Example: "resend"},
		EnvVar{Name: "MAIL_URL", Example: "resend://re_..."}),
	driver("mail/ses", "mail/ses",
		EnvVar{Name: "MAIL_DRIVER", Example: "ses"},
		EnvVar{Name: "MAIL_URL", Example: "ses://default?region=eu-west-1"}),
	driver("cache/redis", "cache/redis",
		EnvVar{Name: "CACHE_DRIVER", Example: "redis"},
		EnvVar{Name: "CACHE_URL", Example: "redis://localhost:6379/0"},
		EnvVar{Name: "CACHE_PREFIX", Example: "{{.Snake}}:"}),
	table(driver("cache/database", "cache/database",
		EnvVar{Name: "CACHE_DRIVER", Example: "database"},
		EnvVar{Name: "CACHE_URL", Example: "cache"}),
		"create_cache_table", `cachedb.CreateTable(ctx)`,
		Import{Name: "cachedb", Path: origoPath + "/cache/database"}),
	driver("session/redis", "session/redis",
		EnvVar{Name: "SESSION_DRIVER", Example: "redis"},
		EnvVar{Name: "SESSION_URL", Example: "redis://localhost:6379/0"},
		EnvVar{Name: "SESSION_PREFIX", Example: "{{.Snake}}:"}),
	table(driver("session/database", "session/database",
		EnvVar{Name: "SESSION_DRIVER", Example: "database"}),
		"create_sessions_table", `sessiondb.CreateTable(ctx)`,
		Import{Name: "sessiondb", Path: origoPath + "/session/database"}),
	driver("drive/s3", "drive/s3",
		EnvVar{Name: "DRIVE_DRIVER", Example: "s3"},
		EnvVar{Name: "DRIVE_URL", Example: "s3://my-bucket?region=eu-central-1"}),
	broker("redis", "redis://localhost:6379/0"),
	broker("postgres", "postgres://localhost:5432/{{.Snake}}"),

	{
		Name:    "auth",
		Needs:   []string{"http", "db", "hash", "session/database"},
		Modules: []string{"auth", "cache"},
		Files: []Template{
			{Path: "models/user.go", Name: "auth/user.go.tmpl"},
			{Path: "accounts/accounts.go", Name: "auth/accounts.go.tmpl"},
			{Path: "accounts/accounts_test.go", Name: "auth/accounts_test.go.tmpl"},
		},
		Migrations: []MakeMigration{{Name: "create_users_table", fields: []string{
			`String("name")`, `String("email").Unique()`,
			`String("password")`, `String("remember_token").Nullable()`,
		}}},
		Edits: []Registration{
			{Dir: "app", Anchor: AppFields, Entry: "auth.Auth[App, models.User]", Imports: []Import{
				{Path: origoPath + "/auth"}, {Path: "{{.Module}}/models"},
			}},
			{Dir: "routes", Anchor: RoutesRegister, Entry: accountRoutes(), Imports: []Import{
				{Path: origoPath + "/core"}, {Path: "{{.Module}}/accounts"},
			}},
		},
	},
	{
		Name: "docker",
		Files: []Template{
			{Path: "Dockerfile", Name: "feature/Dockerfile.tmpl"},
			{Path: ".dockerignore", Name: "feature/dockerignore.tmpl"},
		},
		Ignore: []string{".env.production"},
	},
}

// Features are the names of Recipes.
var Features = func() []string {
	names := make([]string, len(Recipes))
	for i, r := range Recipes {
		names[i] = r.Name
	}
	return names
}()

// channel lists the channel of the package pkg in Channels of origo.Options.
func channel(entry, pkg string) Registration {
	return Registration{
		Dir: "bootstrap", Anchor: BootstrapChannels, Entry: entry,
		Imports: []Import{{Path: origoPath + "/core"}, {Path: origoPath + "/" + pkg}},
	}
}

// linked imports the module pkg in bootstrap, unless the app imports it, or one of the
// modules in or, anywhere else.
func linked(pkg string, or ...string) Registration {
	r := blank(pkg, strings.ToUpper(pkg)+"_* configures it")
	for _, p := range or {
		r.Unless = append(r.Unless, origoPath+"/"+p)
	}
	return r
}

// blank imports the package pkg in bootstrap, unless the app imports it.
func blank(pkg, comment string) Registration {
	p := origoPath + "/" + pkg
	return Registration{Dir: "bootstrap", Anchor: BootstrapImport, Imports: []Import{{Name: "_", Path: p, Comment: comment}}, Unless: []string{p}}
}

// driver imports the package name, such as mail/resend, which adds its driver to the module
// it belongs to. The first of env selects it.
func driver(name, module string, env ...EnvVar) Recipe {
	for i := range env {
		env[i].Optional = true
	}
	return Recipe{
		Name: name, Needs: []string{path.Dir(name)}, Modules: []string{module}, Env: env,
		Edits: []Registration{blank(name, env[0].Name+"="+env[0].Example)},
	}
}

// table adds to a driver that stores its values in the app's database the migration that
// creates its table.
func table(r Recipe, migration, call string, imports ...Import) Recipe {
	r.Needs = append(r.Needs, "db")
	r.Migrations = []MakeMigration{{Name: migration, call: call, imports: imports, doc: "creates the table of origo/" + r.Name}}
	return r
}

// broker sets origo.Config.Broker in Configure, from BROKER_URL.
func broker(name, url string) Recipe {
	return Recipe{
		Name: "broker/" + name, Modules: []string{"broker/" + name},
		Files: []Template{{Path: "bootstrap/broker.go", Name: "feature/broker_" + name + ".go.tmpl"}},
		Edits: []Registration{{Dir: "bootstrap", Anchor: BootstrapConfigure, Entry: "broker(cfg, env)"}},
		Env: []EnvVar{{
			Name: "BROKER_URL", Example: url, Optional: true,
			Comment: "Shares events between the instances of the app; without it they stay in the process.",
		}},
	}
}

// accountRoutes registers the commands of accounts: with auth, every command that clients
// reach says who may call it.
func accountRoutes() string {
	var lines []string
	for _, c := range []struct{ guard, http, fn, summary string }{
		{".Public().With(accounts.LimitRegister)", "POST /register", "Register", "creates an account and logs it in"},
		{".Public()", "POST /login", "Login", "logs a user in"},
		{".WithAuth()", "POST /logout", "Logout", "logs the user out"},
		{"", "GET /me", "Me", "returns the logged-in user"},
	} {
		lines = append(lines, Command{
			Package: "accounts", Func: c.fn, Summary: c.summary, HTTP: c.http, Group: Group{Name: apiGroup.Name + c.guard},
		}.Bind())
	}
	return strings.Join(lines, "\n\t")
}

func randomKey() string {
	key := make([]byte, 32)
	_, _ = rand.Read(key) // never fails
	return base64.StdEncoding.EncodeToString(key)
}
