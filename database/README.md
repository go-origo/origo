# PostgreSQL or SQLite in an Origo command

This example creates a table, seeds a post and lists published titles. It uses Go 1.27 and an empty PostgreSQL database you can write to; [Use SQLite](#use-sqlite) shows the changes for a SQLite file instead. The root module contains the query builder, models and schema builder. The [pgx driver](postgres/), the [SQLite driver](sqlite/) and the [Goose migration runner](migrate/) each have their own Go module.

## Run from this checkout

Until matching releases are available, use a temporary Go workspace. Start in the root of the Origo checkout. These commands create a separate example app and leave the repository's module files alone.

```sh
repo="$PWD"
demo=$(mktemp -d)
cd "$demo"
go mod init example.com/posts
go work init . "$repo" "$repo/database/postgres" "$repo/database/migrate"
```

Save the following as `main.go` in the demo directory.

```go
package main

import (
	"context"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/migrate"
	"github.com/go-origo/origo/database/model"
	_ "github.com/go-origo/origo/database/postgres" // the driver DATABASE_URL selects
	"github.com/go-origo/origo/database/schema"
)

type Post struct {
	ID        int64
	Title     string
	Published bool
}

func createPosts(ctx context.Context) error {
	return schema.Create(ctx, "posts", func(t *schema.Blueprint) {
		t.ID()
		t.String("title").Unique()
		t.Boolean("published").Default(false)
	})
}

func seedPosts(ctx context.Context) error {
	_, _, err := model.FirstOrCreate[Post](ctx,
		db.Values{"title": "First post"}, db.Values{"published": true})
	return err
}

type Titles struct {
	Items []string `json:"items"`
}

func list(ctx context.Context, _ core.NoInput) (Titles, core.NoErrors) {
	posts, err := model.Query[Post]().
		Where(db.Eq("published", true)).
		OrderBy("id").Get(ctx)
	if err != nil {
		return Titles{}, err
	}
	out := Titles{Items: make([]string, len(posts))}
	for i, post := range posts {
		out.Items[i] = post.Title
	}
	return out, nil
}

func main() {
	origo.Run(origo.Options[core.App]{
		Channels: []core.Channel{cli.New(cli.Config{})},
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			m := origo.Section[migrate.Options](cfg)
			m.Migrations = []migrate.Migration{
				{Name: "2026_12_13_120000_create_posts", Run: createPosts},
			}
			m.Seeders = []migrate.Seeder{{Name: "posts", Run: seedPosts}}
		},
		Register: func(app *core.App) {
			app.CLI("posts").Command(list)
		},
	})
}
```

Point `DATABASE_URL` at your disposable database. Check the target before confirming the migration. Without `APP_ENV`, or with `APP_ENV=production`, the CLI prompts before writing.

```sh
export DATABASE_URL='postgres://localhost:5432/origo_demo'
origo migrate:status
origo migrate --seed
origo posts
```

[`origo`](../cmd/origo) builds the app and runs its command; `go run . migrate:status` does the same without it.

The last command prints `{"items":["First post"]}` with indentation. Running the seed again reuses the row by its unique title. Migrations run explicitly. Once applied, keep their names and bodies unchanged and add a new migration for the next change.

## Use SQLite

The [SQLite driver](sqlite/) runs on [modernc.org/sqlite](https://pkg.go.dev/modernc.org/sqlite), a translation of SQLite to Go: it needs no cgo and no server. Add `"$repo/database/sqlite"` to `go work init`, import `github.com/go-origo/origo/database/sqlite` in place of the postgres driver:

```go
import _ "github.com/go-origo/origo/database/sqlite"
```

`DATABASE_URL` takes one of three forms:

| URL | Database |
| --- | --- |
| `sqlite:///var/lib/app/app.db` | a file at an absolute path; its directory must exist |
| `sqlite://storage/app.db` | a file relative to the working directory; its directory must exist |
| `sqlite://:memory:` | a new in-memory database for each pool, lost when the app stops; `deploy:check` warns about it |

Each connection turns on foreign keys, waits up to 5 seconds for a lock (`busy_timeout=5000`), makes `LIKE` match case as PostgreSQL does, and rejects double-quoted string literals, so a misspelled `"column"` fails instead of reading as text.

A file database defaults to WAL with `synchronous=NORMAL`. Readers do not block the writer, but a power loss or system crash can undo recent commits. Pass `?synchronous=full` to `fsync` on every commit. Other journal modes default to `synchronous=FULL`.

A new database file is created readable by its owner only (`0600`), and its `-wal` and `-shm` files take the same mode; an existing file keeps its own. The URL may set `busy_timeout`, `journal_mode` (`wal`, `delete`, `truncate`, `persist`) and `synchronous` (`off`, `normal`, `full`, `extra`); any other parameter fails startup, and no error or message quotes the URL. An in-memory database is shared by every connection of its pool, so `MaxConnections` applies to it too, but without WAL a write waits for every open read (see Locks below).

The builder, models, schema builder, `dbtest.Isolate` and migrations run unchanged. These differences remain:

- **Locks.** SQLite has no row locks. Every transaction begins `IMMEDIATE` and holds the database's write lock until it ends, so `ForUpdate`, `ForShare` and `SkipLocked` are left out of the SQL without weakening what they promise: no row a transaction read can change before it ends. `SkipLocked` waits instead of skipping, and one transaction writes at a time. A `BEGIN` that cannot take the lock within `busy_timeout`, and any `SQLITE_BUSY`, fails as a serialization failure (SQLSTATE `40001`) that `db.Attempts` retries. `db.Isolation` has no effect: SQLite transactions are serializable. Two patterns always fail with `40001` after `busy_timeout`: a write on `db.Outside(ctx)` inside a transaction, which waits for that transaction (use `db.AfterCommit`), and, in memory or with a `journal_mode` other than `wal`, a write while a `Cursor` or a stream is still reading (read the rows first, or use a WAL file, in tests too).
- **Errors.** Unique and primary key violations are `db.ErrConflict` (SQLSTATE `23505`); foreign key, `NOT NULL` and `CHECK` violations report `23503`, `23502` and `23514`, as on PostgreSQL.
- **Types.** The schema builder writes SQLite types with `CHECK` constraints where SQLite would otherwise accept anything: integers in range, numbers in `Float`, the length of `String`, `0` or `1` for `Boolean`, valid JSON, and lowercase UUID text. A raw `numeric` column rounds to a float: keep exact decimals as text or as an integer of the smallest unit. `ID` is `integer PRIMARY KEY AUTOINCREMENT`. Times are stored as UTC text that sorts in time order (`2006-01-02 15:04:05.999999999-07:00`). Only a timestamp column reads back as `time.Time`: an expression such as `max(at)` or `coalesce(at, ...)` has no declared type and returns the text, which does not scan into a `time.Time`. Select the column itself (`ORDER BY at DESC LIMIT 1`), or scan into a `string` and parse it with that layout.
- **Ordering and text.** SQLite sorts `NULL` first in ascending order, PostgreSQL last; add an explicit order on a nullable column where it matters. Text compares byte by byte, not by locale.
- **SQL text.** `ToSQL` returns the PostgreSQL form; `Get` adds `LIMIT -1` before an `OFFSET` without a `LIMIT` and drops locking clauses. Raw SQL passed to `db.Select` or `db.Exec` runs as written, `$n` placeholders included, so write it for SQLite.
- **Migrations.** Goose uses its `sqlite3` dialect. The migration lock is a lock on `<database>-migrate.lock` next to the file, released by the operating system if the runner dies; for an in-memory database it is a lock of its connection in the app. `migrate:fresh` needs no `FreshSchema` and drops every table and view of the database in one transaction. `schema.Drop` refuses a table that others reference, since SQLite would delete or orphan their rows; the [schema package](schema/schema.go) shows how to rebuild such a table.
- **Isolated tests.** `dbtest.Isolate` gives each test a new database file in `t.TempDir()` instead of a schema; an in-memory URL already gives each app its own database.

The [database cache driver](../cache/database/) works on SQLite too. Its calls inside a `db.Transaction` join it there, so a rollback also undoes a lock or a value: take locks before the transaction. `cache.Hit` fails there, so count limits before it too. While a transaction writes, a call that counts a limit waits for it, and fails after `busy_timeout`: keep transactions short. They also follow its rule of one operation at a time, so not from several goroutines, nor while a cursor of the transaction is read. On PostgreSQL they stay outside it.

These parts need PostgreSQL and say so on SQLite: `schema.CreateIndexConcurrently` fails with `db.ErrUnsupported`, and the [PostgreSQL broker](../broker/postgres/) refuses a `sqlite://` URL with `ErrSQLite` (use [broker/redis](../broker/redis/) or the in-process broker). The differential fuzz test of `db.Raw` against PostgreSQL's parser covers PostgreSQL only; a second check in `FuzzRaw` keeps fragments within their bounds for SQLite's lexer.

## Keep more connections open

A pool opens at most 10 connections and keeps up to 2 of them open while they are idle. After a burst of concurrent queries it closes the others, and the next burst opens them again. To keep them, set:

```sh
DATABASE_MAX_IDLE_CONNECTIONS=10
```

`origo new` writes this line to the `.env` of a new app. An existing app adds it to its own, and every app sets it in production, where there is no `.env`. Two limits to know:

- It must not exceed `DATABASE_MAX_CONNECTIONS`, 10 by default, or the app does not start. Lower both together.
- Each pool of each instance of the app, one for every named connection too, then holds up to 10 connections of a PostgreSQL server while it is idle. `DATABASE_MAX_IDLE_TIME=5m` closes those unused for five minutes.

In Go, set `MaxIdleConnections` and `MaxIdleTime` in `Configure` through `origo.Section[db.Config](cfg)`.

## Choose a query API

Inside a command, pass its context to every database operation. The following reads use the same pool. A table query can scan a projection into a smaller struct. A model query loads the model's mapped fields.

```go
var rows []struct{ Title string }
err := db.Select(ctx, &rows, "SELECT title FROM posts WHERE published = $1", true)
// Alternatively:
err = db.Table("posts").Select("title").Where(db.Eq("published", true)).Get(ctx, &rows)
// Or load full models:
posts, err := model.Query[Post]().Where(db.Eq("published", true)).Get(ctx)
```

Use trusted SQL text with `$n` placeholders, which both drivers bind. Map request-controlled sort keys to allowed columns. A valid column name alone does not grant permission to read it. Capture the returned builder when adding a condition. A discarded `Where` leaves the original query unchanged.

### Raw fragments and the compiled SQL

For what the builder does not model, such as `CASE` or a function call, add a raw fragment. Bind every value through `?`, and write `??` for a literal `?`. The compiler numbers the placeholders together with the rest of the statement:

```go
q := db.Table("posts").
	Select("id").
	SelectRaw(db.Raw("CASE WHEN votes > ? THEN 'hot' ELSE 'cold' END", 100), "heat").
	WhereRaw(db.Raw("lower(title) LIKE ?", "a%")).
	OrderByRaw(db.Raw("CASE WHEN user_id = ? THEN 0 ELSE 1 END", me)).
	OrderByDesc("id")

sql, args, err := q.ToSQL()
// SELECT "id", (CASE WHEN votes > $1 THEN 'hot' ELSE 'cold' END) AS "heat" FROM "posts"
// WHERE (lower(title) LIKE $2) ORDER BY (CASE WHEN user_id = $3 THEN 0 ELSE 1 END), "id" DESC
```

`db.Cond(e)` turns a fragment into a `Predicate` for `Or`, `Not` and `Having`. Every fragment is written in parentheses, so `OrderByRawDesc` gives the direction. Model queries offer `WhereRaw`, `OrderByRaw` and `ToSQL` too. A fragment is trusted text, like the SQL passed to `db.Select`. It is rejected when it contains `;`, a comment, `$`, a backslash in a string literal, unbalanced quotes or parentheses, a backtick, nested or unbalanced brackets, a quoted `]` or unbalanced parentheses inside brackets (SQLite quotes identifiers with both), invalid UTF-8, or a `?` touching a letter, digit or `_`. A differential fuzz test checks these rules against PostgreSQL's own parser. `origo check` reports a `db.Raw` call whose SQL is not a constant (code `raw-sql`). Column names in a fragment are written as is: they are not checked against the model or qualified inside subqueries. Cursor pagination, unions and `WithQuery` loads reject a raw order. `ToSQL` returns placeholders and arguments separately. Never interpolate the arguments into the text.

## Encrypt a column

Keep a secret that you read back later, such as the access token of another service, in a `hash.Encrypted` field from [`origo/hash`](../hash/). Give the column the type `text`, because the ciphertext is longer than the value:

```go
type Account struct {
	ID          int64
	Name        string
	GitHubToken *hash.Encrypted[string] `db:"github_token" json:"-"`
}

// Migration: t.Text("github_token").Nullable()

err := model.Update(ctx, &account, db.Values{"github_token": token}) // takes the plain value
client := github(account.GitHubToken.Value)                          // a read decrypts
```

Set `HASH_KEY` to 32 random bytes in base64 (`openssl rand -base64 32`). A model's writes take the plain value or `hash.NewEncrypted(token)`. `db.Table` and `db.Exec` know no model, so pass them `hash.NewEncrypted(token)`: a plain string is stored as plain text. A field without a pointer cannot read `NULL`.

An `Encrypted` prints as `Encrypted([redacted])`, and the app does not start when the output of a command has one without `json:"-"`. Every encryption gives another text, so a model query with a `Where` on the column fails, except with `db.IsNull` and `db.NotNull`. `db.Table` knows no model, and finds nothing. To find a row by a secret, store its SHA-256 in another column. The ciphertext is not bound to its row, so whoever can write to the database can move a value to another row.

A read fails for a value that no key opens, and with it the whole list. So before a column that holds plain values becomes an `Encrypted` field, give it the type `text` and encrypt them in a migration, with `db.Table`, which reads the column as it is. Run it while no copy of the app with the old field is running:

```go
func EncryptGitHubTokens(ctx context.Context) error {
	var rows []struct {
		ID    int64
		Token string `db:"github_token"`
	}
	accounts := db.Table("accounts")
	if err := accounts.Select("id", "github_token").Where(db.NotNull("github_token")).Get(ctx, &rows); err != nil {
		return err
	}
	for _, r := range rows {
		if _, err := accounts.Where(db.Eq("id", r.ID)).Update(ctx, db.Values{"github_token": hash.NewEncrypted(r.Token)}); err != nil {
			return err
		}
	}
	return nil
}
```

To change the key, move the old one to `HASH_PREVIOUS_KEYS` and set a new `HASH_KEY` in every copy of the app. Reads accept both and writes use the new one, so write the column of the rows that still use the old key again. `WithTrashed` includes the soft-deleted ones; leave it out for a model without `DeletedAt`. `model.Update` writes only that column, while `model.Save` would write the whole record as it was read and undo a change made since:

```go
renewed := 0
for a, err := range model.Query[Account]().WithTrashed().Where(db.NotNull("github_token")).LazyByID(ctx, 100) {
	if err != nil {
		return err
	}
	if a.GitHubToken.UsesPreviousKey() {
		if err := model.Update(ctx, &a, db.Values{"github_token": a.GitHubToken.Value}); err != nil {
			return err
		}
		renewed++
	}
}
```

Do the same for every encrypted column, and run it again. Remove the old key only when `renewed` is 0: without it, a value that still uses it is lost.

## See the queries

At the debug level, `log/slog` gets a line for each statement: its SQL with placeholders, how long it took (for a query, until its rows closed) and the dialect. A failed statement also has the class of its error, such as `SQLSTATE 23505`. Bound values are never logged, but a literal written into raw SQL is part of the SQL: bind it instead. The level is that of slog's default logger. With `origo/log`, set it in `.env`:

```sh
LOG_LEVEL=debug
# level=DEBUG msg=query sql="SELECT * FROM \"posts\" WHERE \"user_id\" = $1" duration_ms=0.4 dialect=postgres
```

Without it, set the level of the standard logger in `Configure`:

```go
slog.SetLogLoggerLevel(slog.LevelDebug)
```

To report only the slow ones in production, set a listener in `Configure`:

```go
origo.Section[db.Config](cfg).QueryListener = func(ctx context.Context, q db.ExecutedQuery) {
	if q.Duration > 200*time.Millisecond {
		slog.WarnContext(ctx, "slow query", "connection", q.Connection, "sql", q.SQL, "took", q.Duration, "error", q.ErrorClass)
	}
}
```

It runs after each statement of every connection, including the begin, commit, rollback and savepoints of transactions, and before the call returns, so keep it fast. It gets failed statements too, such as a slow one that the timeout of its command cut off: `ErrorClass` is then the class of the error, and empty for the others.

Do not query the app's database in the listener: log, or hand the data to a goroutine. After a `begin` the transaction already holds a connection. A query of the listener then waits for another one, which can last forever when the pool is full, and on SQLite a write waits for the transaction's lock until the busy timeout and fails.

The statements of `cache/database` and `session/database` are among them, so a test that counts queries sees them too when the cache or the sessions are in the database. Those that `origo/queue` runs for itself, such as polling, reach neither the log nor the listener, nor do the begin, the commit and the version table of `database/migrate`. The statements inside a migration are reported.

## Keep related writes together

Pass the callback context to every write and nested `Call`. A nested `db.Transaction` uses a savepoint. A failed outer transaction discards pending callbacks and events.

```go
err := db.Transaction(ctx, func(tx context.Context) error {
	post := Post{Title: "Second post"}
	if err := model.Create(tx, &post); err != nil {
		return err
	}
	return model.Update(tx, &post, db.Values{"published": true})
})
```

`db.AfterCommit` and event delivery wait for the outermost commit. Callback failures go to `db.Config.AfterCommitError` or the default logger. The write has already committed. Use a transactional queue for work that must survive a process crash.

For more examples see [consumer queries](internal/dbsuite/consumer.go), [relationships and pagination](internal/dbsuite/model.go), [migration tests](migrate/migrate_test.go) and [isolated database tests](internal/dbsuite/factory.go). The [shared suite](internal/dbsuite/) runs against both drivers.
