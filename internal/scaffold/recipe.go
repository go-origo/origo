package scaffold

import (
	"crypto/rand"
	"encoding/base64"
	"path"
	"strings"
)

const origoPath = "github.com/go-origo/origo"

// Recipe is what origo add writes for one feature or driver. The entries, paths and
// examples are text/template sources that see an appData.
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
	// PostgreSQL is set for what does not work on SQLite.
	PostgreSQL bool
	// Next is printed once the recipe is added: how to use it.
	Next string
	// check, if set, runs first. It reports what the app has of the recipe, or why it can't
	// be added.
	check func(*adder) (presence, error)
	// finish, if set, runs after the edits and reports whether it changes anything. again is
	// set for a recipe that was added before.
	finish func(a *adder, again bool) (bool, error)
}

// presence is what an app has of a recipe before it is added.
type presence int

const (
	absent presence = iota
	// added is set when origo add ran before. The app may have changed since, so only edits
	// that are not there are made: files and migrations it lacks were removed.
	added
	// own is set when the app wires the feature in a way of its own.
	own
)

// Template is a file a recipe creates, unless it exists.
type Template struct {
	Path string // relative to the module root
	Name string // of the template, in templates/
	// Declares skips the file when its package already declares this name.
	Declares string
}

// storageIgnore keeps what the app writes to storage out of the repository, and the
// directory in it.
var storageIgnore = Template{Path: "storage/.gitignore", Name: "new/storage.gitignore.tmpl"}

// EnvVar is a variable a recipe documents in .env.example and sets in .env.
type EnvVar struct {
	Name, Example, Comment string
	// Optional variables are written commented out, and only to .env.example: they select
	// a driver that needs a server or an account.
	Optional bool
	// Generate makes the value for .env, such as a key. It is never printed.
	Generate func() string
}

// Recipes are the values of origo add, each after those it needs. A new feature or driver
// is a new entry.
var Recipes = []Recipe{
	{
		Name:  "http",
		Edits: []Registration{channelField(`HTTP: &web.Config{Addr: "127.0.0.1:8080", Health: "/up", Docs: &web.DocsConfig{}}`, "web")},
		Env:   []EnvVar{{Name: "HTTP_ADDR", Example: "127.0.0.1:8080"}},
		Next:  `bind commands in routes.Register on api := a.HTTP("/api").Branch(), with api.HTTP("POST /path"): pages on other origins may call the paths under /api.`,
	},
	{
		Name:  "cli",
		Edits: []Registration{channelField(`CLI: &cli.Config{}`, "cli")},
		Next:  `bind commands in routes.Register with a.CLI("name").`,
	},
	{
		Name:  "mcp",
		Edits: []Registration{channelField(`MCP: &mcp.Config{ {{- if .HTTP}}Path: "/mcp"{{end}}}`, "mcp")},
		Next:  `bind commands in routes.Register with a.MCP("tool_name"); the app serves them on stdio with "<app> mcp".`,
	},
	{
		Name:  "ws",
		Needs: []string{"http"},
		Edits: []Registration{channelField(`WS: &ws.Config{}`, "ws")},
		Next:  `bind commands in routes.Register with a.WS("method").`,
	},
	{
		Name:  "cron",
		Edits: []Registration{channelField(`Cron: &cron.Config{}`, "cron")},
		Next:  `schedule commands in routes.Register with a.Cron("@every 1h"), or write one with origo make:job.`,
	},
	database("db", "postgres", "postgres://localhost:5432/{{.Snake}}"),
	database("sqlite", "sqlite", "sqlite://storage/app.db"),
	{
		Name:    "grpc",
		Modules: []string{"grpc"},
		Edits:   []Registration{channel(`grpc.New(grpc.Config{Addr: "127.0.0.1:9090", Reflection: true})`, "grpc")},
		Next:    `bind commands in routes.Register with a.GRPC("pkg.v1.Service/Method").`,
	},
	{
		Name:    "hash",
		Modules: []string{"hash"},
		Edits:   []Registration{linked("hash", "auth")},
		Env: []EnvVar{{
			Name: "HASH_KEY", Generate: randomKey,
			Comment: "Encrypts values and remember cookies: openssl rand -base64 32 makes one.",
		}},
		Next: `call hash.Make(ctx, password) and hash.Check(ctx, password, hashed) from a command.`,
	},
	{
		Name:    "cache",
		Modules: []string{"cache"},
		Edits:   []Registration{linked("cache")},
		Env:     []EnvVar{{Name: "CACHE_DRIVER", Example: "memory"}},
		Next:    `call cache.Remember, cache.Put or cache.Get on the ctx of a command.`,
	},
	{
		Name:    "mail",
		Modules: []string{"mail"},
		Edits:   []Registration{linked("mail")},
		Env: []EnvVar{
			{Name: "MAIL_DRIVER", Example: "log", Comment: "log writes the messages to the log instead of sending them."},
			{Name: "MAIL_FROM_ADDRESS", Example: "hello@example.com"},
		},
		Next: `call mail.Send(ctx, msg) or mail.To(user).Send(ctx, mailable) from a command.`,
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
		Next: `call drive.Put, drive.Get or drive.Disk(name) on the ctx of a command.`,
	},
	{
		Name:    "session",
		Needs:   []string{"http"},
		Modules: []string{"session"},
		Edits:   []Registration{linked("session", "auth")},
		Env: []EnvVar{{
			Name: "SESSION_DRIVER", Example: "{{if .Auth}}database{{else}}memory{{end}}",
			Comment: "{{if .Auth}}" + databaseSessions + "{{else}}" + memorySessions + "{{end}}.",
		}},
		Next: `call session.Put, session.Value or, after a login, session.SetUser on the ctx of a command served over HTTP.`,
	},
	{
		Name:       "queue",
		Needs:      []string{"db"},
		Modules:    []string{"queue"},
		PostgreSQL: true,
		Edits: []Registration{
			channel(`queue.New()`, "queue"),
			{
				Dir: "app", Anchor: AppFields, Entry: "queue.Console[App]",
				Imports: []Import{{Path: origoPath + "/queue"}}, Unless: []string{origoPath + "/queue.Console"},
			},
		},
		Migrations: []MakeMigration{{
			Name: "create_queue_tables", call: "queue.Migrate(ctx)", noTransaction: true,
			doc: "creates the tables of origo/queue", imports: []Import{{Path: origoPath + "/queue"}},
		}},
		Next: `bind a command in routes.Register with a.Queue("emails.welcome"), and dispatch it with queue.Job[Input]("emails.welcome").Dispatch(ctx, in). Run origo migrate first.`,
	},

	driver("mail/resend", "mail", "",
		EnvVar{Name: "MAIL_DRIVER", Example: "resend"},
		EnvVar{Name: "MAIL_URL", Example: "resend://re_..."}),
	driver("mail/ses", "mail/ses", "",
		EnvVar{Name: "MAIL_DRIVER", Example: "ses"},
		EnvVar{Name: "MAIL_URL", Example: "ses://default?region=eu-west-1"}),
	driver("cache/redis", "cache/redis", "cacheredis",
		EnvVar{Name: "CACHE_DRIVER", Example: "redis"},
		EnvVar{Name: "CACHE_URL", Example: "redis://localhost:6379/0"},
		EnvVar{Name: "CACHE_PREFIX", Example: "{{.Snake}}:"}),
	table(driver("cache/database", "cache/database", "cachedb",
		EnvVar{Name: "CACHE_DRIVER", Example: "database"},
		EnvVar{Name: "CACHE_URL", Example: "cache"}),
		true, "create_cache_table", `schema.Create(ctx, "cache", cachedb.Table)`,
		Import{Name: "cachedb", Path: origoPath + "/cache/database"}, Import{Path: origoPath + "/database/schema"}),
	driver("session/redis", "session/redis", "sessionredis",
		EnvVar{Name: "SESSION_DRIVER", Example: "redis"},
		EnvVar{Name: "SESSION_URL", Example: "redis://localhost:6379/0"},
		EnvVar{Name: "SESSION_PREFIX", Example: "{{.Snake}}:"}),
	table(driver("session/database", "session/database", "sessiondb",
		EnvVar{Name: "SESSION_DRIVER", Example: "database"}),
		false, "create_sessions_table", `sessiondb.CreateTable(ctx)`,
		Import{Name: "sessiondb", Path: origoPath + "/session/database"}),
	driver("drive/s3", "drive/s3", "",
		EnvVar{Name: "DRIVE_DRIVER", Example: "s3"},
		EnvVar{Name: "DRIVE_URL", Example: "s3://my-bucket?region=eu-central-1"}),
	broker("redis", "redis://localhost:6379/0"),
	broker("postgres", "postgres://localhost:5432/{{.Snake}}"),

	{
		Name:    "auth",
		Needs:   []string{"http", "db", "hash", "session/database"},
		Modules: []string{"auth", "cache"},
		check:   checkAuth,
		Files: []Template{
			{Path: "models/user.go", Name: "auth/user.go.tmpl"},
			{Path: "accounts/accounts.go", Name: "auth/accounts.go.tmpl"},
			{Path: "accounts/accounts_test.go", Name: "auth/accounts_test.go.tmpl"},
		},
		Migrations: []MakeMigration{{Name: "create_users_table", fields: []field{
			{Blueprint: `String("name")`}, {Blueprint: `String("email").Unique()`},
			{Blueprint: `String("password")`}, {Blueprint: `String("remember_token").Nullable()`},
		}}},
		Edits: []Registration{
			{Dir: "app", Anchor: AppFields, Entry: "auth.Auth[App, models.User]", Imports: []Import{
				{Path: origoPath + "/auth"}, {Path: "{{.Module}}/models"},
			}, Unless: []string{origoPath + "/auth.Auth"}},
			{Dir: "bootstrap", Anchor: BootstrapModels, Entry: "model.Of[models.User]()", Imports: []Import{
				{Path: origoPath + "/database/model"}, {Path: "{{.Module}}/models"},
			}, Unless: []string{origoPath + "/database/model.Of[User]"}},
		},
		finish: finishAuth,
		Next: `POST {{.Prefix}}/register, POST {{.Prefix}}/login, POST {{.Prefix}}/logout and GET {{.Prefix}}/me are in accounts/. Run origo migrate first. ` +
			"A new command takes the user with `ext:\"auth\"`, or goes behind WithAuth or Public, or the app does not start. With origo dev running, try:\n\n" +
			`	curl --json '{"name":"Ada","email":"ada@example.com","password":"correct horse"}' localhost:8080{{.Prefix}}/register`,
	},
	{
		Name: "docker",
		Files: []Template{
			{Path: "Dockerfile", Name: "add/Dockerfile.tmpl"},
			{Path: ".dockerignore", Name: "add/dockerignore.tmpl"},
		},
		Ignore: []string{".env.production"},
		Next: `docker build -t {{.Snake}} . builds the image, for every role of the app. No .env goes into it: write the variables of production in .env.production, without quotes around the values, which Docker would keep{{if .HTTP}}, and without HTTP_ADDR, so that the app listens on PORT, 8080 in the image{{end}}. Then, in this order:

	docker run --rm --env-file .env.production {{.Snake}} deploy:check   # what the configuration lacks
	docker run --rm{{if .SQLite}} -v {{.Snake}}-data:/home/nonroot{{end}} --env-file .env.production {{.Snake}} migrate --yes  # with a database, before each release
	docker run{{if .HTTP}} -p 8080:8080{{end}}{{if .SQLite}} -v {{.Snake}}-data:/home/nonroot{{end}} --env-file .env.production {{.Snake}}
{{- if .SQLite}}

The volume {{.Snake}}-data keeps the database file, which would go away with its container.
{{- else}}
	docker run --stop-timeout 40 --env-file .env.production {{.Snake}} queue:work  # with origo/queue, a worker

With a worker, give the container that serves -e QUEUE_QUEUES=default=0, or it works the queues too: name every queue there, as in default=0,mail=0.
{{- end}}
{{- if .HTTP}}

The app answers health checks at Health of web.Config, /up in an app of origo new.{{end}}`,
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

// channelField sets a field of origo.Config, whose type is in the package pkg of origo.
func channelField(entry, pkg string) Registration {
	return Registration{Dir: "config", Anchor: ConfigOrigo, Entry: entry, Imports: []Import{{Path: origoPath + "/" + pkg}}}
}

// channel lists a channel of the module pkg in origo.Config.Channels.
func channel(entry, pkg string) Registration {
	return Registration{
		Dir: "config", Anchor: ConfigChannels, Entry: entry,
		Imports: []Import{{Path: origoPath + "/core"}, {Path: origoPath + "/" + pkg}}, Unless: []string{origoPath + "/" + pkg + ".New"},
	}
}

// linked imports the module pkg in bootstrap, unless the app imports it, or one of the
// modules that do, anywhere else.
func linked(pkg string, or ...string) Registration {
	r := Registration{Dir: "bootstrap", Anchor: BootstrapImport, Imports: []Import{{
		Name: "_", Path: origoPath + "/" + pkg, Comment: strings.ToUpper(pkg) + "_* configures it",
	}}}
	for _, p := range append(or, pkg) {
		r.Unless = append(r.Unless, origoPath+"/"+p)
	}
	return r
}

// driver lists the Driver of the package name, such as mail/resend, in the config of the
// module it belongs to. alias is its name in bootstrap when the last element of its path
// is taken by another driver's.
func driver(name, module, alias string, env ...EnvVar) Recipe {
	of := path.Dir(name)
	pkg := alias
	if pkg == "" {
		pkg = path.Base(name)
	}
	for i := range env {
		env[i].Optional = true
	}
	return Recipe{
		Name: name, Needs: []string{of}, Modules: []string{module}, Env: env,
		Edits: []Registration{{
			Dir: "bootstrap", Anchor: BootstrapDrivers, Of: origoPath + "/" + of, Entry: pkg + ".Driver",
			Imports: []Import{{Path: origoPath + "/" + of}, {Name: alias, Path: origoPath + "/" + name}},
			Unless:  []string{origoPath + "/" + name + ".Driver"},
		}},
		Next: env[0].Name + "=" + env[0].Example + " selects it: see .env.example.",
	}
}

// table adds to a driver that stores its values in the app's database the migration that
// creates its table.
func table(r Recipe, postgres bool, migration, call string, imports ...Import) Recipe {
	r.Needs = append(r.Needs, "db")
	r.PostgreSQL = postgres
	r.Migrations = []MakeMigration{{Name: migration, call: call, imports: imports, doc: "creates the table of origo/" + r.Name}}
	r.Next += " Run origo migrate first."
	return r
}

// database wires origo/database with the driver of database/<driver>.
func database(name, driver, url string) Recipe {
	r := Recipe{
		Name: name, Needs: []string{"cli"}, Modules: []string{"database/migrate", "database/" + driver},
		check: checkDatabase,
		Files: []Template{
			{Path: "app/migrations.go", Name: "new/app_migrations.go.tmpl", Declares: "Migrations"},
			{Path: "database/migrations/migrations.go", Name: "new/migrations.go.tmpl", Declares: "All"},
		},
		Edits: []Registration{
			{Dir: "app", Anchor: AppFields, Entry: "Migrations", Unless: []string{"{{.Module}}/app.Migrations"}},
			{Dir: "bootstrap", Anchor: BootstrapApp, Entry: `{{template "new/migrate.tmpl" .}}`, Imports: []Import{
				{Path: origoPath + "/database/migrate"}, {Path: "{{.Module}}/database/migrations"},
			}, Unless: []string{origoPath + "/database/migrate.New"}},
			{
				Dir: "bootstrap", Anchor: BootstrapConfigure, Entry: `{{template "new/configure_db.tmpl" .}}`,
				Imports: []Import{{Name: "db", Path: origoPath + "/database"}, {Path: origoPath + "/database/" + driver}},
				Unless:  []string{origoPath + "/database/" + driver + ".Driver"},
			},
		},
		Env:  []EnvVar{{Name: "DATABASE_URL", Example: url}},
		Next: `origo make:resource --register Post writes a model with its migration and commands, and origo migrate creates the tables of DATABASE_URL.`,
	}
	if driver == "sqlite" {
		r.Env[0].Comment = "A file in storage, created on first use."
		r.Files = append(r.Files, storageIgnore)
	}
	return r
}

// broker sets origo.Config.Broker in Configure, from BROKER_URL.
func broker(name, url string) Recipe {
	return Recipe{
		Name: "broker/" + name, Modules: []string{"broker/" + name},
		check: checkBroker(name),
		Files: []Template{{Path: "bootstrap/broker.go", Name: "add/broker_" + name + ".go.tmpl", Declares: "broker"}},
		Edits: []Registration{{Dir: "bootstrap", Anchor: BootstrapConfigure, Entry: "broker(cfg, env)", Unless: []string{"{{.Module}}/bootstrap.broker"}}},
		Env: []EnvVar{{
			Name: "BROKER_URL", Example: url, Optional: true,
			Comment: "Shares events between the instances of the app; without it they stay in the process.",
		}},
		Next: "BROKER_URL turns it on: see .env.example.",
	}
}

func randomKey() string {
	key := make([]byte, 32)
	_, _ = rand.Read(key) // never fails
	return base64.StdEncoding.EncodeToString(key)
}
