package queue_test

import (
	"context"
	"io"
	"os"
	"sync/atomic"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/dbtest"
	"github.com/go-origo/origo/database/migrate"
	"github.com/go-origo/origo/database/postgres"
	"github.com/go-origo/origo/database/schema"
	"github.com/go-origo/origo/database/sqlite"
	"github.com/go-origo/origo/queue"
	"github.com/go-origo/origo/queue/queuetest"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
)

// The app of an ordinary user of the package: only DATABASE_URL and QUEUE_DRIVER differ
// between a laptop and production.

type registerInput struct {
	Email string `json:"email" validate:"required,email"`
}

type registerOutput struct {
	ID int `json:"id"`
}

func register(ctx context.Context, in registerInput) (registerOutput, core.NoErrors) {
	var out registerOutput
	err := db.Transaction(ctx, func(ctx context.Context) error {
		if err := db.SelectOne(ctx, &out, "INSERT INTO users (email) VALUES ($1) RETURNING id", in.Email); err != nil {
			return err
		}
		return welcomeJob.Dispatch(ctx, welcome{UserID: out.ID})
	})
	return out, err
}

type Migrations = migrate.Commands[userApp] // its own name: Commands is a method of core.Core

type userApp struct {
	core.Core[userApp]
	Migrations
	queue.Queue[userApp]
}

func bootstrap(env map[string]string, sent *atomic.Int64) origo.Options[userApp] {
	return origo.Options[userApp]{
		Env: origo.NewEnv(env),
		App: userApp{Migrations: migrate.New[userApp](migrate.Options{Migrations: []migrate.Migration{
			{Name: "2026_12_28_000000_create_queue_tables", Run: queue.Migrate, NoTransaction: true},
			{Name: "2026_12_28_000001_create_users_table", Run: func(ctx context.Context) error {
				return schema.Create(ctx, "users", func(t *schema.Blueprint) {
					t.ID()
					t.String("email")
				})
			}},
		}})},
		Config: origo.Config{
			Channels: []core.Channel{web.New(web.Config{}), cli.New(cli.Config{Out: io.Discard}), queue.New()},
		},
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			if c := origo.Section[db.Config](cfg); c.URL != "" {
				c.Drivers = []db.Driver{sqlite.Driver, postgres.Driver} // DATABASE_URL picks
			}
		},
		Register: func(a *userApp) {
			a.HTTP("POST /register").Command(register)
			a.QUEUE("emails.welcome", queue.Attempts(5)).Command(func(_ context.Context, in welcome) (core.NoOutput, core.NoErrors) {
				sent.Add(int64(in.UserID))
				return core.NoOutput{}, nil
			})
		},
	}
}

func TestUserApp(t *testing.T) {
	file := "sqlite://" + t.TempDir() + "/app.db"
	for name, env := range map[string]map[string]string{
		"local":      {"DATABASE_URL": file},
		"production": {"DATABASE_URL": os.Getenv("ORIGO_TEST_POSTGRES_DSN"), "QUEUE_QUEUES": "default=2"},
		"no worker":  {"DATABASE_URL": file, "QUEUE_DRIVER": "sync"},
	} {
		t.Run(name, func(t *testing.T) {
			if env["DATABASE_URL"] == "" {
				t.Skip("ORIGO_TEST_POSTGRES_DSN is not set")
			}
			var sent atomic.Int64
			o, _ := dbtest.Isolate(t, bootstrap(env, &sent))
			c := origotest.New(t, o)
			c.CLI("migrate", "--yes").OK()
			c.HTTP("POST /register", origotest.JSON(registerInput{Email: "ada@example.com"})).OK()
			if env["QUEUE_DRIVER"] != "sync" {
				if sent.Load() != 0 {
					t.Error("the job ran before a worker")
				}
				c.CLI("queue:work", "--stop-when-empty").OK()
			}
			if sent.Load() != 1 {
				t.Errorf("the job ran for user %d", sent.Load())
			}
		})
	}
}

func TestUserAppRecordsJobs(t *testing.T) {
	var sent atomic.Int64
	o, jobs := queuetest.Isolate(bootstrap(map[string]string{"DATABASE_URL": "sqlite://" + t.TempDir() + "/app.db"}, &sent))
	c := origotest.New(t, o)
	c.CLI("migrate", "--yes").OK()
	c.HTTP("POST /register", origotest.JSON(registerInput{Email: "ada@example.com"})).OK()
	queuetest.AssertDispatched(t, jobs, welcomeJob)
	if sent.Load() != 0 {
		t.Error("a recorded job ran")
	}
}
