package migrate

import (
	"context"
	"errors"
	"strings"

	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/database/internal/plan"
)

// Commands is an extension adding the commands of Register to an app type
// of its own: embed migrate.New[App](opts) in App.
type Commands[S any] struct {
	core.Ext[S]
	opts Options
}

// New returns the Commands extension for opts.
func New[S any](opts Options) Commands[S] { return Commands[S]{opts: opts} }

// Setup registers the commands.
func (c *Commands[S]) Setup(app *core.App) error { return Register(app, c.opts) }

// Refused is the failure of a destructive command the environment forbids.
type Refused struct {
	core.Forbidden[Refused] `message:"migrate:fresh runs only in an environment of Options.Disposable, never in an empty or production one"`
}

type (
	// MigrateInput is the input of migrate and migrate:fresh.
	MigrateInput struct {
		// Seed runs every seeder after the migrations succeed.
		Seed bool `json:"seed"`
	}
	// SeedInput is the input of db:seed.
	SeedInput struct {
		// Only is a comma-separated list of seeders to run instead of all.
		Only string `json:"only"`
	}
	// MigrateOutput reports what migrate, migrate:fresh and db:seed did.
	MigrateOutput struct {
		Target  string    `json:"target"`
		Applied []Applied `json:"applied"`
		Seeded  []string  `json:"seeded,omitempty"`
	}
	// StatusOutput lists the migrations of migrate:status.
	StatusOutput struct {
		Target     string  `json:"target"`
		Migrations []State `json:"migrations"`
	}
)

// Register adds CLI-only commands to app: migrate [--seed], migrate:status,
// db:seed [--only=a,b] and migrate:fresh [--seed]. No other channel exposes
// them. In an empty or "production" Environment the writes ask to confirm
// unless --yes is given; migrate:fresh always asks, and refuses any
// environment outside Options.Disposable whatever the answer.
func Register(app *core.App, opts Options) error {
	if _, err := opts.check(); err != nil {
		return err
	}
	var confirm []core.CLIOption
	if opts.Environment == "" || strings.EqualFold(opts.Environment, "production") {
		confirm = []core.CLIOption{cli.Confirm("Write to the " + envName(opts) + " database?")}
	}
	app.CLI("migrate", confirm...).
		Doc(core.Doc{Summary: "Apply pending migrations"}).
		Command(func(ctx context.Context, in MigrateInput) (MigrateOutput, core.NoErrors) {
			out, err := migrateCmd(ctx, opts, in.Seed, Up)
			return out, err
		})
	app.CLI("migrate:status").
		Doc(core.Doc{Summary: "List migrations and their state"}).
		Command(func(ctx context.Context, _ core.NoInput) (StatusOutput, core.NoErrors) {
			target, err := plan.Target(ctx)
			if err != nil {
				return StatusOutput{}, err
			}
			states, err := Status(ctx, opts)
			return StatusOutput{target, states}, err
		})
	app.CLI("db:seed", confirm...).
		Doc(core.Doc{Summary: "Run seeders in one transaction"}).
		Command(func(ctx context.Context, in SeedInput) (MigrateOutput, core.NoErrors) {
			target, err := plan.Target(ctx)
			if err != nil {
				return MigrateOutput{}, err
			}
			var names []string
			if in.Only != "" {
				names = strings.Split(in.Only, ",")
			}
			seeded, err := Seed(ctx, opts, names...)
			return MigrateOutput{Target: target, Seeded: seeded}, err
		})
	app.CLI("migrate:fresh", cli.Confirm("Drop every table of the "+envName(opts)+" schema and migrate again?")).
		Doc(core.Doc{Summary: "Drop the disposable schema and apply every migration"}).
		Command(func(ctx context.Context, in MigrateInput) (MigrateOutput, core.Err[Refused]) {
			if opts.disposable(ctx) != nil {
				return MigrateOutput{}, Refused{}
			}
			out, err := migrateCmd(ctx, opts, in.Seed, Fresh)
			return out, err
		})
	return nil
}

func envName(o Options) string {
	if o.Environment == "" {
		return "unnamed environment's"
	}
	return o.Environment
}

func migrateCmd(ctx context.Context, o Options, seed bool, run func(context.Context, Options) ([]Applied, error)) (MigrateOutput, error) {
	target, err := plan.Target(ctx)
	if err != nil {
		return MigrateOutput{}, err
	}
	out := MigrateOutput{Target: target}
	if out.Applied, err = run(ctx, o); err != nil {
		return out, err
	}
	if out.Applied == nil {
		out.Applied = []Applied{}
	}
	if seed {
		// A failed seed leaves the migrations applied.
		if out.Seeded, err = Seed(ctx, o); err != nil {
			return out, errors.Join(errors.New("the migrations succeeded but seeding failed"), err)
		}
	}
	return out, nil
}
