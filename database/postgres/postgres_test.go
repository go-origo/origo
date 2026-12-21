package postgres_test

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/internal/dbsuite"
	"github.com/go-origo/origo/database/postgres"
)

// dsnVar names the only variable these tests read: an explicit, disposable
// test database. They never fall back to DATABASE_URL.
const dsnVar = "ORIGO_TEST_POSTGRES_DSN"

// testDSN returns the test database, skipping without one outside CI: with
// CI's PostgreSQL service a missing DSN must fail, not pass by skipping.
func testDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv(dsnVar)
	if dsn == "" {
		if os.Getenv("CI") != "" {
			t.Fatalf("%s is required in CI", dsnVar)
		}
		t.Skipf("set %s to a disposable PostgreSQL database to run integration tests", dsnVar)
	}
	return dsn
}

func target(t *testing.T) dbsuite.Target {
	return dbsuite.Target{Driver: postgres.Driver, URL: testDSN(t), SlowSQL: "SELECT pg_sleep(5)"}
}

func TestSuite(t *testing.T) { dbsuite.Run(t, target(t)) }

func TestRetryOnSerializationFailure(t *testing.T) {
	p := dbsuite.NewApp(t, target(t), 1)
	attempts := 0
	err := p.Run(func(ctx context.Context) error {
		return db.Transaction(ctx, func(ctx context.Context) error {
			attempts++
			if err := db.Table("audits").Insert(ctx, db.Values{"post_id": attempts}); err != nil {
				return err
			}
			if attempts == 1 {
				_, err := db.Exec(ctx, "DO $$ BEGIN RAISE EXCEPTION 'conflict' USING ERRCODE = '40001'; END $$")
				return err
			}
			return nil
		}, db.Attempts(3), db.Isolation(2))
	})
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	_ = p.Run(func(ctx context.Context) error { return db.Select(ctx, &ids, "SELECT post_id FROM audits") })
	if attempts != 2 || len(ids) != 1 || ids[0] != 2 {
		t.Fatalf("attempts %d rows %v", attempts, ids)
	}
}

// TestCheckMissingTLSFiles checks that env:check accepts a URL whose TLS
// files exist only on the server that connects.
func TestCheckMissingTLSFiles(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	for _, url := range []string{
		"postgres://app:secret@db.internal:5432/app?sslmode=verify-full&sslrootcert=" + missing + "/ca.pem",
		"postgres://app:secret@db.internal:5432/app?sslmode=require&sslcert=" + missing + "/c.pem&sslkey=" + missing + "/c.key",
	} {
		if err := postgres.Driver.Check(url); err != nil {
			t.Errorf("Check(%q) = %v", url, err)
		}
	}
	for _, url := range []string{
		"postgres://u:hunter2@host:notaport/db",
		"postgres://app@db.internal/app?sslmode=bogus&sslrootcert=" + missing + "/ca.pem",
	} {
		if err := postgres.Driver.Check(url); err == nil || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("Check(%q) = %v", url, err)
		}
	}
}

func TestInvalidURLHidesSecret(t *testing.T) {
	for _, args := range [][]string{nil, {"env:check", "--example="}} {
		opts := origo.Options[core.App]{
			Env: origo.NewEnv(map[string]string{"DATABASE_URL": "postgres://u:hunter2@host:notaport/db"}),
			Configure: func(cfg *origo.Config, _ *origo.Env) {
				origo.Section[db.Config](cfg).Drivers = []db.Driver{postgres.Driver}
			},
		}
		if args == nil {
			_, err := origo.New(opts)
			if err == nil || strings.Contains(err.Error(), "hunter2") {
				t.Fatalf("New = %v", err)
			}
			continue
		}
		var out, errOut strings.Builder
		_, code := origo.Builtin(opts, args, &out, &errOut)
		if code != 1 || !strings.Contains(out.String(), "invalid URL for driver postgres") || strings.Contains(out.String()+errOut.String(), "hunter2") {
			t.Fatalf("env:check exit %d: %s%s", code, &out, &errOut)
		}
	}
}

// pgx decodes a jsonb[] given as text and encodes it again in binary.
func TestJSONArraysKeepIntegers(t *testing.T) {
	c, err := postgres.Driver.Connect(testDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	pool := sql.OpenDB(c)
	defer pool.Close()
	for _, typ := range []string{"json", "jsonb"} {
		var got string
		const n = "9007199254740993"
		if err := pool.QueryRowContext(t.Context(), "SELECT ($1::"+typ+"[])[1]::text", "{"+n+"}").Scan(&got); err != nil || got != n {
			t.Errorf("%s = %q, %v, want %s", typ, got, err, n)
		}
		if err := pool.QueryRowContext(t.Context(), "SELECT ($1::"+typ+"[])[1]::text", `{"1 2"}`).Scan(&got); err == nil {
			t.Errorf("%s accepted two values as %q", typ, got)
		}
	}
}
