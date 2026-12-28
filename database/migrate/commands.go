package migrate

import (
	"cmp"
	"context"
	"errors"
	"strings"

	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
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
	core.Forbidden[Refused] `message:"migrate:fresh runs only where APP_ENV is in Options.Disposable, never in production or without APP_ENV, and on PostgreSQL needs Options.FreshSchema"`
}

// Failed is the failure of a migration. Unlike other errors it shows what the
// database answered: only the command line sees it.
type Failed struct {
	core.Conflict[Failed]
	message string
}

// Error names the migration and the reason.
func (f Failed) Error() string { return f.message }

// failed returns err as Failed when a migration failed.
func failed(err error) error {
	m, ok := errors.AsType[*migrationError](err)
	if !ok {
		return err
	}
	f := Failed{message: m.Error()}
	if e, ok := errors.AsType[*db.Error](err); ok {
		// Unwrap has the category, if any, and then the driver's error, if any.
		if causes := e.Unwrap(); len(causes) > 0 && !errors.Is(causes[len(causes)-1], e.Kind) {
			f.message += ": " + causes[len(causes)-1].Error()
		}
	}
	return f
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

// questionKey holds the func(context.Context) string of what a command asks first,
// which returns "" when it need not ask.
type questionKey struct{}

func question(ctx context.Context) string {
	if cmd := core.Current(ctx).Command; cmd != nil {
		if v, _ := cmd.Value(questionKey{}); v != nil {
			return v.(func(context.Context) string)(ctx)
		}
	}
	return ""
}

// CLIConfirm is what the command that ctx runs asks before it writes, as Register says.
func (MigrateInput) CLIConfirm(ctx context.Context) string { return question(ctx) }

// CLIConfirm is what the command that ctx runs asks before it writes, as Register says.
func (SeedInput) CLIConfirm(ctx context.Context) string { return question(ctx) }

// Register adds CLI-only commands to app: migrate [--seed], migrate:status,
// db:seed [--only=a,b] and migrate:fresh [--seed]. No other channel exposes
// them. In an empty or "production" environment the writes ask to confirm
// unless --yes is given; migrate:fresh always asks, and refuses any
// environment outside Options.Disposable whatever the answer.
func Register(app *core.App, opts Options) error {
	if _, err := opts.check(); err != nil {
		return err
	}
	write := func(ctx context.Context) string {
		env := opts.environment(ctx)
		if !production(env) {
			return ""
		}
		return "Write to the " + cmp.Or(env, "unnamed environment's") + " database?"
	}
	drop := func(ctx context.Context) string {
		return "Drop every table of the " + cmp.Or(opts.environment(ctx), "unnamed environment's") + " schema and migrate again?"
	}
	app.Set(questionKey{}, write).CLI("migrate").
		Doc(core.Doc{Summary: "Apply pending migrations"}).
		Command(func(ctx context.Context, in MigrateInput) (MigrateOutput, core.Err[Failed]) {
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
	app.Set(questionKey{}, write).CLI("db:seed").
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
	app.Set(questionKey{}, drop).CLI("migrate:fresh").
		Doc(core.Doc{Summary: "Drop the disposable schema and apply every migration"}).
		Command(func(ctx context.Context, in MigrateInput) (MigrateOutput, core.Err2[Refused, Failed]) {
			if opts.disposable(ctx) != nil {
				return MigrateOutput{}, Refused{}
			}
			out, err := migrateCmd(ctx, opts, in.Seed, Fresh)
			return out, err
		})
	return nil
}

func migrateCmd(ctx context.Context, o Options, seed bool, run func(context.Context, Options) ([]Applied, error)) (MigrateOutput, error) {
	target, err := plan.Target(ctx)
	if err != nil {
		return MigrateOutput{}, err
	}
	out := MigrateOutput{Target: target}
	if out.Applied, err = run(ctx, o); err != nil {
		return out, failed(err)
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
