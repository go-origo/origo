# blogapp

An [origo](https://github.com/go-origo/origo) app on HTTP, CLI and PostgreSQL,
made by the `origo` command:

```sh
origo new --with=http,cli,db --origo-version v0.3.0 \
	--module github.com/go-origo/origo/examples/blogapp blogapp
cd blogapp
origo make:resource --channels=http,cli Post
```

then wired as `make:resource` prints (the model in `bootstrap`, the migration
in `migrations.All`, the commands in `routes`), which `make:resource --register`
now does itself. It lives in the `examples`
module, so it has no `go.mod` of its own, and the generated `hello` command
was removed.

## Run it

```sh
export DATABASE_URL=postgres://localhost:5432/blogapp   # or put it in .env (see .env.example)
origo migrate                   # create the posts table (asks first; --yes skips the question)
origo dev                       # serve on 127.0.0.1:8080, rebuilding on every change
```

```sh
origo route:list
origo posts create --title "Hello"
origo posts list
curl -H 'Content-Type: application/json' -d '{"title":"Hi"}' localhost:8080/posts
curl -X PATCH -H 'Content-Type: application/json' -d '{"title":"Changed"}' localhost:8080/posts/1
```

Without `DATABASE_URL` the app still starts and builds; the database stays off.

## Layout

- `main.go` runs `bootstrap.Options()`: the name, the channels, the migrations and
  the routes, which `routes/` binds to the commands.
- `models/post.go` is the model, `database/migrations/` its migration,
  `database/factories/` its factory.
- `posts/` holds the CRUD commands (`Create`, `Get`, `List` paginated,
  `Update` through `model.Patch`, `Delete`).

## Tests

```sh
go test ./blogapp/...                                       # from examples/
DATABASE_URL=postgres://... go test ./blogapp/posts         # also runs the commands
```

`posts` runs every command against `DATABASE_URL` in a schema of its own
(`dbtest.Isolate`) and is skipped without it. Use a disposable database.
