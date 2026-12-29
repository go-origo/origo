package sqlitetest

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/dbtest"
	"github.com/go-origo/origo/database/model"
	"github.com/go-origo/origo/database/schema"
	"github.com/go-origo/origo/hash"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
)

type DeployHook struct {
	URL    string `json:"url"`
	Secret string `json:"secret"`
}

type Account struct {
	ID          int64
	TeamID      int64
	Name        string
	GitHubToken hash.Encrypted[string]      `db:"github_token" json:"-"`
	Codes       *hash.Encrypted[[]string]   `json:"-"`
	Hook        *hash.Encrypted[DeployHook] `json:"-"`
	DeletedAt   model.DeletedAt             `json:"-"`
}

type Team struct {
	ID       int64
	Accounts []Account `model:"has_many"`
}

const (
	accountsTable = "accounts"
	secret        = "ghp_secret"
)

func newKey() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.StdEncoding.EncodeToString(b)
}

// cipher returns what an app with key stores for plain.
func cipher(t *testing.T, key, plain string) string {
	t.Helper()
	var out string
	var err error
	var cmd *core.Command[core.NoInput, core.NoOutput]
	app, nerr := origo.New(origo.Options[core.App]{
		Env: origo.NewEnv(map[string]string{"HASH_KEY": key}),
		Register: func(a *core.App) {
			cmd = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				out, err = hash.NewEncrypted(plain).EncryptColumn(ctx)
				return core.NoOutput{}, nil
			})
		},
	})
	if nerr != nil {
		t.Fatal(nerr)
	}
	defer func() { _ = app.Close(context.Background()) }()
	if _, cerr := cmd.Call(t.Context(), core.NoInput{}); cerr != nil || err != nil {
		t.Fatal(cerr, err)
	}
	return out
}

// eachAccounts runs f on every database with an empty accounts table.
func eachAccounts(t *testing.T, env map[string]string, f func(t *testing.T, run func(func(context.Context) error))) {
	for name, target := range sessionTargets(t) {
		t.Run(name, func(t *testing.T) {
			vars := map[string]string{"DATABASE_URL": target.url}
			for k, v := range env {
				vars[k] = v
			}
			opts, d := dbtest.Isolate(t, origo.Options[core.App]{
				Env: origo.NewEnv(vars),
				Configure: func(cfg *origo.Config, _ *origo.Env) {
					c := origo.Section[db.Config](cfg)
					c.Drivers = []db.Driver{target.driver}
					c.Models = []db.Model{model.Of[Account](), model.Of[Team]()}
				},
			})
			origotest.New(t, opts)
			run := func(f func(context.Context) error) {
				t.Helper()
				if err := d.Run(f); err != nil {
					t.Fatal(err)
				}
			}
			run(func(ctx context.Context) error {
				return errors.Join(
					schema.Create(ctx, "teams", func(t *schema.Blueprint) { t.ID() }),
					schema.Create(ctx, accountsTable, func(t *schema.Blueprint) {
						t.ID()
						t.BigInteger("team_id").Default(0)
						t.String("name").Unique()
						t.Text("github_token")
						t.Text("codes").Nullable()
						t.Text("hook").Nullable()
						t.SoftDeletes()
					}))
			})
			f(t, run)
		})
	}
}

// stored returns the text in column of the account called name.
func stored(ctx context.Context, t *testing.T, name, column string) *string {
	t.Helper()
	var out *string
	if err := db.Table(accountsTable).Select(column).Where(db.Eq("name", name)).Sole(ctx, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// checkToken checks that the token of the account called name is stored
// encrypted and reads back as want.
func checkToken(ctx context.Context, t *testing.T, step, name, want string) {
	t.Helper()
	if raw := stored(ctx, t, name, "github_token"); raw == nil || strings.Contains(*raw, want) {
		t.Errorf("%s: the column holds %v", step, raw)
	}
	got, err := model.Query[Account]().Where(db.Eq("name", name)).Sole(ctx)
	if err != nil {
		t.Fatalf("%s: %v", step, err)
	}
	if got.GitHubToken.Value != want || got.GitHubToken.UsesPreviousKey() {
		t.Errorf("%s: read %q, previous key %t, want %q", step, got.GitHubToken.Value, got.GitHubToken.UsesPreviousKey(), want)
	}
}

func TestEncryptedColumnWrites(t *testing.T) {
	eachAccounts(t, map[string]string{"HASH_KEY": newKey()}, func(t *testing.T, run func(func(context.Context) error)) {
		run(func(ctx context.Context) error {
			must := func(step string, err error) {
				t.Helper()
				if err != nil {
					t.Fatalf("%s: %v", step, err)
				}
			}
			a := Account{Name: "ana", GitHubToken: hash.NewEncrypted(secret), Codes: new(hash.NewEncrypted([]string{"7f3a", "91c2"}))}
			must("Create", model.Create(ctx, &a))
			checkToken(ctx, t, "Create", "ana", secret)
			if a.GitHubToken.Value != secret || a.Hook != nil || a.Codes == nil || !slices.Equal(a.Codes.Value, []string{"7f3a", "91c2"}) {
				t.Errorf("Create refreshed %q, %v, %v", a.GitHubToken.Value, a.Codes, a.Hook)
			}
			if codes := stored(ctx, t, "ana", "codes"); codes == nil || strings.Contains(*codes, "7f3a") {
				t.Errorf("codes column holds %v", codes)
			}
			if hook := stored(ctx, t, "ana", "hook"); hook != nil {
				t.Errorf("a nil field stored %q, want NULL", *hook)
			}

			hook := DeployHook{URL: "https://example.com/deploy", Secret: "s3"}
			must("Update", model.Update(ctx, &a, db.Values{"github_token": "ghp_update", "codes": nil, "hook": hook}))
			checkToken(ctx, t, "Update", "ana", "ghp_update")
			if a.GitHubToken.Value != "ghp_update" || a.Codes != nil || a.Hook == nil || a.Hook.Value != hook {
				t.Errorf("Update refreshed %q, %v, %v", a.GitHubToken.Value, a.Codes, a.Hook)
			}
			must("Update with an Encrypted", model.Update(ctx, &a, db.Values{"github_token": hash.NewEncrypted("ghp_wrapped"), "codes": &[]string{"b1"}, "hook": (*DeployHook)(nil)}))
			checkToken(ctx, t, "Update with an Encrypted", "ana", "ghp_wrapped")
			if a.Hook != nil || a.Codes == nil || !slices.Equal(a.Codes.Value, []string{"b1"}) {
				t.Errorf("Update with pointers refreshed %v, %v", a.Codes, a.Hook)
			}

			a.GitHubToken.Value = "ghp_save"
			must("Save", model.Save(ctx, &a))
			checkToken(ctx, t, "Save", "ana", "ghp_save")

			type patch struct {
				Token core.Sometimes[string]      `db:"github_token"`
				Codes core.Sometimes[*[]string]   `db:"codes"`
				Hook  core.Sometimes[*DeployHook] `db:"hook"`
			}
			must("Patch", model.Patch(ctx, &a, patch{
				Token: core.Sometimes[string]{Value: "ghp_patch", Present: true},
				Codes: core.Sometimes[*[]string]{Present: true},
				Hook:  core.Sometimes[*DeployHook]{Value: &hook, Present: true},
			}))
			checkToken(ctx, t, "Patch", "ana", "ghp_patch")
			if a.Codes != nil || a.Hook == nil || a.Hook.Value != hook {
				t.Errorf("Patch refreshed %v, %v", a.Codes, a.Hook)
			}

			n, err := model.Query[Account]().Where(db.Eq("name", "ana")).Update(ctx, db.Values{"github_token": "ghp_bulk", "codes": []string{"c2"}, "hook": nil})
			if err != nil || n != 1 {
				t.Fatalf("bulk Update = %d, %v", n, err)
			}
			checkToken(ctx, t, "bulk Update", "ana", "ghp_bulk")
			if codes := stored(ctx, t, "ana", "codes"); codes == nil || strings.Contains(*codes, "c2\"") {
				t.Errorf("after the bulk Update, the codes column holds %v", codes)
			}

			up := Account{Name: "ana", GitHubToken: hash.NewEncrypted("ghp_upsert")}
			must("Upsert", model.Upsert(ctx, &up, db.Conflict("name"), db.UpdateColumns("github_token")))
			checkToken(ctx, t, "Upsert", "ana", "ghp_upsert")

			must("InsertMany", model.InsertMany(ctx, []Account{{Name: "bea", GitHubToken: hash.NewEncrypted("ghp_many")}}))
			checkToken(ctx, t, "InsertMany", "bea", "ghp_many")
			must("CreateMany", model.CreateMany(ctx, []Account{{Name: "cleo", GitHubToken: hash.NewEncrypted("ghp_each")}}))
			checkToken(ctx, t, "CreateMany", "cleo", "ghp_each")
			if _, _, err := model.FirstOrCreate[Account](ctx, db.Values{"name": "dan"}, db.Values{"github_token": "ghp_first"}); err != nil {
				t.Fatal(err)
			}
			checkToken(ctx, t, "FirstOrCreate", "dan", "ghp_first")

			must("table Insert", db.Table(accountsTable).Insert(ctx, db.Values{"name": "eve", "github_token": hash.NewEncrypted("ghp_table"), "codes": (*hash.Encrypted[[]string])(nil)}))
			checkToken(ctx, t, "table Insert", "eve", "ghp_table")
			_, err = db.Exec(ctx, "UPDATE accounts SET github_token = $1 WHERE name = $2", new(hash.NewEncrypted("ghp_exec")), "eve")
			must("Exec", err)
			checkToken(ctx, t, "Exec", "eve", "ghp_exec")

			for _, bad := range []any{42, []string{"ghp_bad"}, nil, new("ghp_bad")} {
				if err := model.Update(ctx, &a, db.Values{"github_token": bad}); !errors.Is(err, db.ErrInvalidQuery) || !strings.Contains(err.Error(), "github_token") {
					t.Errorf("Update with a %T = %v", bad, err)
				}
				if _, err := model.Query[Account]().AllowGlobal().Update(ctx, db.Values{"github_token": bad}); !errors.Is(err, db.ErrInvalidQuery) {
					t.Errorf("bulk Update with a %T = %v", bad, err)
				}
			}
			checkToken(ctx, t, "a refused Update", "ana", "ghp_upsert")
			return nil
		})
	})
}

func TestEncryptedColumnReads(t *testing.T) {
	eachAccounts(t, map[string]string{"HASH_KEY": newKey()}, func(t *testing.T, run func(func(context.Context) error)) {
		run(func(ctx context.Context) error {
			if _, err := db.Exec(ctx, "INSERT INTO teams DEFAULT VALUES"); err != nil {
				return err
			}
			for _, name := range []string{"ana", "bea"} {
				a := Account{TeamID: 1, Name: name, GitHubToken: hash.NewEncrypted("ghp_" + name)}
				if err := model.Create(ctx, &a); err != nil {
					return err
				}
			}
			team, err := model.Query[Team]().With("accounts").Sole(ctx)
			if err != nil {
				return err
			}
			check := func(step string, got []Account) {
				t.Helper()
				if len(got) != 2 || got[0].GitHubToken.Value != "ghp_ana" || got[1].GitHubToken.Value != "ghp_bea" || got[0].Codes != nil {
					t.Errorf("%s = %d accounts, %v", step, len(got), got)
				}
			}
			check("With", team.Accounts)
			var raw []Account
			if err := db.Select(ctx, &raw, "SELECT * FROM accounts ORDER BY id"); err != nil {
				return err
			}
			check("Select", raw)
			var streamed []Account
			for a, err := range model.Query[Account]().OrderBy("id").Cursor(ctx) {
				if err != nil {
					return err
				}
				streamed = append(streamed, a)
			}
			check("Cursor", streamed)
			tokens, err := db.Pluck[hash.Encrypted[string]](ctx, db.Table(accountsTable).OrderBy("id"), "github_token")
			if err != nil || len(tokens) != 2 || tokens[1].Value != "ghp_bea" {
				t.Errorf("Pluck = %d tokens, %v", len(tokens), err)
			}
			codes, err := db.Pluck[*hash.Encrypted[[]string]](ctx, db.Table(accountsTable), "codes")
			if err != nil || len(codes) != 2 || codes[0] != nil {
				t.Errorf("Pluck of NULL = %v, %v", codes, err)
			}
			_, err = db.Pluck[hash.Encrypted[[]string]](ctx, db.Table(accountsTable), "codes")
			if err == nil || !strings.Contains(err.Error(), `"codes"`) || !strings.Contains(err.Error(), "*hash.Encrypted[[]string]") {
				t.Errorf("Pluck of NULL without a pointer = %v", err)
			}

			// Each encryption differs, so Eq would find nothing and Ne every row.
			for name, p := range map[string]db.Predicate{
				"Eq":        db.Eq("github_token", "ghp_ana"),
				"Encrypted": db.Eq("github_token", hash.NewEncrypted("ghp_ana")),
				"Ne":        db.Ne("accounts.github_token", "ghp_ana"),
				"Not":       db.And(db.Eq("id", 1), db.Not(db.In("github_token", "ghp_ana"))),
				"Like":      db.StartsWith("github_token", "ghp_"),
				"column":    db.Eq("name", db.Col("github_token")),
			} {
				_, count := model.Query[Account]().Where(p).Count(ctx)
				_, del := model.Query[Account]().Where(p).Delete(ctx)
				_, has := model.Query[Team]().WhereHas("accounts", p).Count(ctx)
				for _, err := range []error{count, del, has} {
					if !errors.Is(err, db.ErrInvalidPredicate) || !strings.Contains(err.Error(), "encrypted") || strings.Contains(err.Error(), "ghp_ana") {
						t.Errorf("%s on the column = %v, want ErrInvalidPredicate", name, err)
					}
				}
			}
			if n, err := model.Query[Account]().Where(db.IsNull("codes"), db.NotNull("github_token")).Count(ctx); n != 2 || err != nil {
				t.Errorf("IsNull = %d, %v", n, err)
			}

			var logged bytes.Buffer
			slog.New(slog.NewTextHandler(&logged, nil)).Info("account", "account", streamed[0])
			if s := logged.String() + fmt.Sprintf("%+v %#v", streamed[0], streamed[0]); strings.Contains(s, "ghp_") || !strings.Contains(s, "Encrypted([redacted])") {
				t.Errorf("logged %s", s)
			}
			return nil
		})
	})
}

func TestEncryptedColumnRotation(t *testing.T) {
	previous, current := newKey(), newKey()
	old := cipher(t, previous, secret)
	eachAccounts(t, map[string]string{"HASH_KEY": current, "HASH_PREVIOUS_KEYS": previous}, func(t *testing.T, run func(func(context.Context) error)) {
		run(func(ctx context.Context) error {
			if err := errors.Join(
				db.Table(accountsTable).Insert(ctx, db.Values{"name": "ana", "github_token": old}),
				db.Table(accountsTable).Insert(ctx, db.Values{"name": "bea", "github_token": old, "deleted_at": core.Now(ctx)}),
			); err != nil {
				return err
			}
			renewed := 0
			for a, err := range model.Query[Account]().WithTrashed().Where(db.NotNull("github_token")).LazyByID(ctx, 100) {
				if err != nil {
					return err
				}
				// The app keeps running: someone changes the row after the read.
				if _, err := db.Table(accountsTable).Where(db.Eq("id", a.ID)).Update(ctx, db.Values{"team_id": 7}); err != nil {
					return err
				}
				if a.GitHubToken.Value != secret || !a.GitHubToken.UsesPreviousKey() {
					t.Errorf("read %q, previous key %t", a.GitHubToken.Value, a.GitHubToken.UsesPreviousKey())
				}
				if err := model.Update(ctx, &a, db.Values{"github_token": a.GitHubToken.Value}); err != nil {
					return err
				}
				if a.GitHubToken.UsesPreviousKey() || a.TeamID != 7 {
					t.Errorf("after Update: previous key %t, team %d, want false and 7", a.GitHubToken.UsesPreviousKey(), a.TeamID)
				}
				renewed++
			}
			if renewed != 2 {
				t.Errorf("renewed %d accounts, want 2", renewed)
			}
			all, err := model.Query[Account]().WithTrashed().Get(ctx)
			if err != nil || slices.ContainsFunc(all, func(a Account) bool { return a.GitHubToken.UsesPreviousKey() }) {
				t.Errorf("a row still uses the previous key, %v", err)
			}
			checkToken(ctx, t, "Update", "ana", secret)
			return nil
		})
	})
}

// The migration of the README, which encrypts the plain values a column holds.
func TestEncryptPlainColumn(t *testing.T) {
	eachAccounts(t, map[string]string{"HASH_KEY": newKey()}, func(t *testing.T, run func(func(context.Context) error)) {
		run(func(ctx context.Context) error {
			accounts := db.Table(accountsTable)
			if err := accounts.Insert(ctx, db.Values{"name": "ana", "github_token": secret}); err != nil {
				return err
			}
			var rows []struct {
				ID    int64
				Token string `db:"github_token"`
			}
			if err := accounts.Select("id", "github_token").Where(db.NotNull("github_token")).Get(ctx, &rows); err != nil {
				return err
			}
			for _, r := range rows {
				if _, err := accounts.Where(db.Eq("id", r.ID)).Update(ctx, db.Values{"github_token": hash.NewEncrypted(r.Token)}); err != nil {
					return err
				}
			}
			checkToken(ctx, t, "the migration", "ana", secret)
			return nil
		})
	})
}

func TestEncryptedColumnFailures(t *testing.T) {
	lost := cipher(t, newKey(), secret)
	t.Run("another key", func(t *testing.T) {
		eachAccounts(t, map[string]string{"HASH_KEY": newKey()}, func(t *testing.T, run func(func(context.Context) error)) {
			run(func(ctx context.Context) error {
				if err := db.Table(accountsTable).Insert(ctx, db.Values{"name": "ana", "github_token": lost}); err != nil {
					return err
				}
				got, err := model.Query[Account]().Get(ctx)
				if !errors.Is(err, hash.ErrDecrypt) || got != nil || !strings.Contains(err.Error(), `"github_token"`) {
					t.Errorf("Get = %d accounts, %v", len(got), err)
				}
				for a, err := range model.Query[Account]().Cursor(ctx) {
					if !errors.Is(err, hash.ErrDecrypt) || a.Name != "" {
						t.Errorf("Cursor = %v, %v", a, err)
					}
				}
				// Plain text in the column is no ciphertext either.
				if _, err := db.Exec(ctx, "UPDATE accounts SET github_token = $1", secret); err != nil {
					return err
				}
				if _, err := model.Query[Account]().Get(ctx); !errors.Is(err, hash.ErrDecrypt) || strings.Contains(err.Error(), secret) {
					t.Errorf("Get of plain text = %v", err)
				}
				return nil
			})
		})
	})
	t.Run("no key", func(t *testing.T) {
		eachAccounts(t, nil, func(t *testing.T, run func(func(context.Context) error)) {
			run(func(ctx context.Context) error {
				a := Account{Name: "ana", GitHubToken: hash.NewEncrypted(secret)}
				if err := model.Create(ctx, &a); !errors.Is(err, hash.ErrNoKey) || !strings.Contains(err.Error(), "HASH_KEY") || strings.Contains(err.Error(), secret) {
					t.Errorf("Create = %v", err)
				}
				if n, err := model.Query[Account]().Count(ctx); n != 0 || err != nil {
					t.Errorf("Create without a key left %d rows, %v", n, err)
				}
				return nil
			})
		})
	})
}

// TestEncryptedOutput checks that a model with an encrypted field goes to a client
// without it, and only when the field says so.
func TestEncryptedOutput(t *testing.T) {
	app := func(routes func(*core.App)) origo.Options[core.App] {
		return origo.Options[core.App]{
			Config:   origo.Config{Channels: []core.Channel{web.New(web.Config{})}},
			Env:      origo.NewEnv(map[string]string{"HASH_KEY": newKey()}),
			Register: routes,
		}
	}
	client := origotest.New(t, app(func(a *core.App) {
		a.HTTP("GET /account").Command(func(context.Context, core.NoInput) (Account, core.NoErrors) {
			return Account{ID: 1, Name: "ana", GitHubToken: hash.NewEncrypted(secret)}, nil
		})
	}))
	client.HTTP("GET /account").OK().JSONEq(`{"ID":1,"TeamID":0,"Name":"ana"}`)

	type untagged struct{ Token hash.Encrypted[string] }
	_, err := origo.New(app(func(a *core.App) {
		a.HTTP("GET /account").Command(func(context.Context, core.NoInput) (untagged, core.NoErrors) { return untagged{}, nil })
	}))
	if err == nil || !strings.Contains(err.Error(), "untagged.Token") || !strings.Contains(err.Error(), "encrypted_test.go:") {
		t.Errorf("New with an untagged field = %v", err)
	}
}
