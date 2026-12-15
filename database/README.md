# PostgreSQL in an Origo command

This example creates a table, seeds a post and lists published titles. It uses Go 1.27 and an empty PostgreSQL database you can write to. The root module contains the query builder, models and schema builder. The [pgx driver](postgres/) and [Goose migration runner](migrate/) each have their own Go module.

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
	"log"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/migrate"
	"github.com/go-origo/origo/database/model"
	"github.com/go-origo/origo/database/postgres"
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
		Config: origo.Config{CLI: &cli.Config{}},
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			c := origo.Section[db.Config](cfg)
			c.Drivers = []db.Driver{postgres.Driver}
			c.Models = []db.Model{model.Of[Post]()}
		},
		Routes: func(app *core.App) {
			err := migrate.Register(app, migrate.Options{
				Migrations: []migrate.Migration{
					{Name: "2026_12_13_120000_create_posts", Run: createPosts},
				},
				Seeders: []migrate.Seeder{{Name: "posts", Run: seedPosts}},
			})
			if err != nil {
				log.Panic(err)
			}
			app.CLI("posts").Command(list)
		},
	})
}
```

Point `DATABASE_URL` at your disposable database. Check the target before confirming the migration. The example leaves the environment unset, so the CLI prompts before writing.

```sh
export DATABASE_URL='postgres://localhost:5432/origo_demo'
origo migrate:status
origo migrate --seed
origo posts
```

[`origo`](../cmd/origo) builds the app and runs its command; `go run . migrate:status` does the same without it.

The last command prints `{"items":["First post"]}` with indentation. Running the seed again reuses the row by its unique title. Migrations run explicitly. Once applied, keep their names and bodies unchanged and add a new migration for the next change.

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

Use trusted SQL text with PostgreSQL placeholders. Map request-controlled sort keys to allowed columns. A valid column name alone does not grant permission to read it. Capture the returned builder when adding a condition. A discarded `Where` leaves the original query unchanged.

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

`db.Cond(e)` turns a fragment into a `Predicate` for `Or`, `Not` and `Having`. Every fragment is written in parentheses, so `OrderByRawDesc` gives the direction. Model queries offer `WhereRaw`, `OrderByRaw` and `ToSQL` too. A fragment is trusted text, like the SQL passed to `db.Select`. It is rejected when it contains `;`, a comment, `$`, a backslash in a string literal, unbalanced quotes or parentheses, invalid UTF-8, or a `?` touching a letter, digit or `_`. A differential fuzz test checks these rules against PostgreSQL's own parser. `origo check` reports a `db.Raw` call whose SQL is not a constant (code `raw-sql`). Column names in a fragment are written as is: they are not checked against the model or qualified inside subqueries. Cursor pagination, unions and `WithQuery` loads reject a raw order. `ToSQL` returns placeholders and arguments separately. Never interpolate the arguments into the text.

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

For more examples see [consumer queries](postgres/consumer_test.go), [relationships and pagination](postgres/model_test.go), [migration tests](migrate/migrate_test.go) and [isolated database tests](postgres/dbtest_test.go).
