# gowuwu

## Questo file

Questo file descrive gowuwu come se esistesse già.
Copre solo come si usa: la discussione sul design sta altrove.
Il codice non gira ancora.

gowuwu è un framework Go: scrivi un metodo e lo esponi su HTTP, CLI, MCP e cron.
Il modulo è `github.com/gowuwu/gowuwu`. Ogni sezione aggiunge un concetto alla stessa app di todo, il modulo `todoapp`.

## 1. Un comando

Un comando è un metodo Go sulla struct dell'app.

```go
type Todo struct {
	ID    string `json:"id"`
	Owner string `json:"owner"`
	Title string `json:"title"`
}

type Todos struct{ db *DB }

func NewTodos(db *DB) *Todos { return &Todos{db: db} }

func (t *Todos) List(c *app.Ctx[app.NoInput]) ([]Todo, error) { return t.db.List(c) }
```

- `c` è un `context.Context`. `app.NoInput` indica un comando senza input. `c.Log()` dà un logger: `c.Log().Info("listing todos")`.
- Le dipendenze arrivano dal costruttore `NewTodos(db)`, mai dal contesto. `DB` e `OpenDB` sono lo store dell'app.

## 2. Il server

```go
func main() {
	s := app.New(app.WithHTTP(":8080"), app.WithCLI(), app.WithMCP())
	s.Run()
}
```

- I canali sono spenti di default. Si accendono con `app.WithHTTP(addr)`, `app.WithCLI()`, `app.WithMCP()` e `app.WithCron()`.
- `s.Run()` controlla tutto: tag, route, nomi, plugin. Stampa tutti gli errori e non parte se qualcosa non va. SIGTERM chiude il server in modo pulito.

## 3. Le op

Un'op collega un comando ai canali. Nel main, tra `app.New` e `s.Run`:

```go
db := OpenDB()
todos := NewTodos(db)
g := s.Group("todos")
g.Handle("list", todos.List).Get("").CLI().MCP().Doc(app.Doc{Summary: "List todos"})
```

- `Handle` prende il nome, che si scrive sempre, e il comando. Il nome completo è `todos.list`: è l'operationId, il comando CLI `todoapp todos list` e il tool MCP `todos.list`.
- `.Get(path)` espone l'op su HTTP, qui come `GET /todos`. Gli altri metodi sono `.Post`, `.Put`, `.Patch` e `.Delete`.
- `.CLI()`, `.MCP()` e `.Cron(spec)` aggiungono gli altri canali.
- I canali si scrivono solo qui, nel main. Un'op senza canali è un errore di boot.
- `.Doc` si scrive sempre. La leggono `--help` della CLI, la descrizione del tool MCP, il piano e il modulo `openapi` se c'è.
- Ogni op ha un effetto del package `effect`: `effect.Read`, `effect.Write` o `effect.Destructive`. Deriva dal metodo HTTP: GET è `effect.Read`, DELETE è `effect.Destructive`, gli altri sono `effect.Write`.
- Un'op senza HTTP scrive l'effetto nella doc: `app.Doc{Effect: effect.Write}`. MCP usa l'effetto per gli hint del tool.
- Un gruppo dà un prefisso al nome (`todos.`) e un prefisso al path (`/todos`).

## 4. Come si usa

```txt
todoapp serve
todoapp todos list
todoapp mcp
```

- `todoapp serve` avvia il server HTTP. `todoapp todos list` esegue l'op e stampa il JSON.
- `todoapp mcp` è MCP su stdio. La voce in `.mcp.json` è `{"command": "todoapp", "args": ["mcp"]}`. MCP su HTTP si accende con `app.WithMCP(channel.MCPConfig{Path: "/mcp"})`.
- Su errore la CLI scrive `CODE: title: detail` su stderr ed esce con 1, o con 2 per input non valido.

## 5. Input

Ogni campo dell'input dice da dove arriva.

| Tag | Sorgente |
| --- | --- |
| `path` | un segmento del path |
| `query` | la query string |
| `header` | un header |
| `cookie` | un cookie |
| `form` | un campo di form |
| `json` | un campo del body JSON |
| `body:"raw"` | tutto il body, come `[]byte` o `io.Reader` |
| `plugin:"ns.name"` | un valore preciso di un plugin |
| nessun tag | lo dà un plugin, per tipo (es. `User User`) |

```go
type GetTodo struct {
	ID string `path:"id"`
}

func (t *Todos) Get(c *app.Ctx[GetTodo]) (Todo, error) {
	return t.db.Get(c, c.Input.ID)
}

g.Handle("get", todos.Get).Get("/{id}").CLI().MCP().Doc(app.Doc{Summary: "Get a todo"})
```

- `c.Input` è già letto e validato. Un puntatore è opzionale. `default:"20"` imposta un default. Il body scrive solo i campi `json`.

```go
type ListTodos struct {
	Limit int `query:"limit" default:"20"`
}

type UpdateTodo struct {
	ID    string  `path:"id"`
	Title *string `json:"title"`
}
```

- `List` ora prende `*app.Ctx[ListTodos]`.
- `opt.Nullable[T]` distingue assente, `null` e un valore: con ``Note opt.Nullable[string] `json:"note"` ``, `"note": null` cancella la nota e senza `note` resta com'è.
- Un campo senza tag di tipo base (`string`, `int`…) è un errore di boot.
- Sulla CLI i campi `path` diventano argomenti e gli altri `--flag`: `todoapp todos update 1 --title "Buy milk"`. Su MCP tutto è un solo oggetto JSON.

## 6. Errori

Gli errori vengono dal package `problem` (RFC 9457).

```go
var ErrNotFound = problem.New(http.StatusNotFound, "TODO_NOT_FOUND", "Todo not found")

// quando la todo non c'è:
return Todo{}, ErrNotFound.Detail("no todo with id %q", c.Input.ID)
```

- `Doc{Errors: []error{ErrNotFound}}` elenca gli errori dell'op per `--help`, MCP e OpenAPI.
- `problem.Typed[T]` aggiunge un payload tipato. Con `type Quota struct{ Max int }` e `var ErrTooMany = problem.Typed[Quota](http.StatusTooManyRequests, "TOO_MANY_TODOS", "Too many todos")`, il comando fa `return Todo{}, ErrTooMany.With(Quota{Max: 500})`.
- `app.WithProblemBase(url)` imposta la base di `type`.

| Canale | Cosa succede con un errore |
| --- | --- |
| HTTP | `application/problem+json` |
| CLI | stderr più un exit code |
| MCP | un risultato `isError` con il JSON del problem |

- Gli status di successo sono 200, 201 per POST e 204 quando il comando restituisce solo `error`. Gli errori sono sempre in inglese.

## 7. Validazione

Tag e metodo `Validate` lavorano insieme.

```go
type CreateTodo struct {
	Title string `json:"title" validate:"required,max=200"`
}

func (in CreateTodo) Validate() error {
	if in.Title == "inbox" {
		return problem.Invalid("title", `"inbox" is reserved`)
	}
	return nil
}
```

- I tag `validate` usano le parole del validator go-playground.
- `Validate` è opzionale e gira dopo i tag. Valgono entrambi.
- Gli errori escono come 422. `problem.Invalid(field, msg)` lega l'errore a un campo.
- Le regole dei tag compaiono in `--help`, nello schema MCP e nella spec OpenAPI (con il modulo `openapi`).

## 8. Cron

Un'op con `.Cron` gira a orario. Il canale si accende con `app.WithCron()`.

```go
func (t *Todos) Remind(c *app.Ctx[app.NoInput]) error { return t.db.RemindOpen(c) }

s.Group("jobs").Handle("remind", todos.Remind).Cron("0 8 * * *").
	Doc(app.Doc{Summary: "Remind owners of open todos", Effect: effect.Write})
```

- Il comando non ha input utente: usa `app.NoInput` e prende il resto dalla sua struct, come `t.db`.

## 9. Plugin

Un plugin influenza la catena delle op dove lo metti: lavora su ogni richiesta, prima e intorno al comando. È un valore. Questo dà l'utente corrente:

```go
type User struct{ ID, Org, Role string }

var ErrUnauthenticated = problem.New(http.StatusUnauthorized, "UNAUTHENTICATED", "Authentication required")

var session = &app.Plugin{
	Name: "session",
	Provide: app.Provide(func(c *app.Context) (User, error) {
		token := os.Getenv("TODOAPP_TOKEN")
		if r := c.Request(); r != nil {
			token = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		}
		if u, ok := verify(token); ok {
			return u, nil
		}
		return User{}, ErrUnauthenticated
	}),
	Doc: app.Doc{Errors: []error{ErrUnauthenticated}},
}
```

- Il gruppo lo usa con `g := s.Group("todos").Use(session)`, e da qui ogni input delle todo lo chiede per tipo con un campo `User User`:

```go
type GetTodo struct {
	User User
	ID   string `path:"id"`
}
```

- `session` è codice dell'app. `verify` controlla il token con la libreria di auth che preferisci.
- `c.Request()` è la richiesta HTTP su HTTP e su MCP via HTTP. È nil su CLI, cron e MCP stdio: lì l'esempio legge il token da `TODOAPP_TOKEN`, una scelta dell'app.
- I campi sono `Name`, `Channels`, `Provide`, `Guard`, `Around` e `Doc`. `Channels` è un `[]channel.Kind` (`channel.HTTP`, `channel.CLI`, `channel.MCP`, `channel.Cron`); di default sono tutti.
- `Provide` è `app.Provide(f)`. `f` riceve `c` e anche valori di altri plugin: `func(c *app.Context, u User) (Org, error)`. Ogni valore dato ha un nome solo, e si controlla al boot.
- `Guard` è `app.Guard(f)`, un controllo che rifiuta con un problem. `Around` è `func(c *app.Context, next func(*app.Context) error) error`. Avvolge il resto: serve per trace, tempi e tutto ciò che accade dopo il comando.
- Un plugin gira solo dove lo metti: `s.Use(...)` sull'app, `g.Use(...)` su un gruppo, `.Use(...)` su un'op. L'ordine è quello scritto: app, gruppo, op.
- Un'op che non vuole un plugin sta in un gruppo senza quel plugin. `g.Group("")` è un sottogruppo che aggiunge solo plugin.
- Un campo che chiede un tipo che nessun plugin della catena dà è un errore di boot. Un'op che funziona senza utente non usa `session`.
- I plugin girano e solo dopo si legge il body: senza token la risposta è 401, non 422.

## 10. Moduli

Un modulo può intaccare tutta l'app: installa plugin ovunque, monta le sue route, parte e si ferma con il server. Le op e i loro canali restano nel main. È un valore con metodi opzionali: `Setup(s *app.Server) error`, `Start(ctx) error` e `Stop(ctx) error`.

```go
s.Modules(
	security.New(security.Config{CORS: security.CORS{Origins: []string{"https://todo.example"}}}),
	observability.New(observability.Config{Addr: ":9090", Ready: observability.Checks{"db": db.Ping}}),
	openapi.New(openapi.Config{UI: "/docs"}),
)
```

- In `Setup` un modulo installa i suoi plugin per tutta l'app (`s.Use`) e monta le sue route fuori dalle op. Basta aggiungere il modulo.
- Un modulo non espone mai op sui canali. Dà comandi, e il main li registra come gli altri. Qui `cl := cleanup.New(cleanup.Config{Days: 90})` è un modulo dell'app con il comando `Purge`:

```go
s.Group("jobs").Handle("purge", cl.Purge).Cron("0 3 * * *").
	Doc(app.Doc{Summary: "Purge old todos", Effect: effect.Destructive})
```

- `s.Modules(a, b, c)` è l'ordine di Start, dei loro plugin e della richiesta. Stop gira al contrario.
- La config è una struct o opzioni `With*`. Il valore zero è il default. I plugin per alcune op soltanto sono campi del modulo, da usare dove vuoi (es. `Need` del modulo `authz`).

I moduli pronti:

- **`security`** installa header di sicurezza, CORS, CSRF e rate limit su tutta l'app.
- **`observability`** installa il tracing e serve `/livez`, `/readyz` e `/metrics` sulla sua porta. I check di readiness stanno in `Ready`.
- **`openapi`** è spento se non lo aggiungi, come ogni modulo fuori da `s.Modules`. `openapi.New(openapi.Config{UI: "/docs"})` serve `/openapi.json` e la UI.
- **`authz`** gestisce i permessi.

Un modulo si scrive così:

```go
package cachectl

type Config struct{ MaxAge int } // secondi; zero è no-store

type Module struct {
	cfg     Config
	Headers *app.Plugin
}

func New(cfg Config) *Module {
	m := &Module{cfg: cfg}
	m.Headers = &app.Plugin{Name: "cachectl", Channels: []channel.Kind{channel.HTTP}, Around: m.around}
	return m
}

func (m *Module) Setup(s *app.Server) error {
	if m.cfg.MaxAge < 0 {
		return errors.New("cachectl: MaxAge must be >= 0")
	}
	s.Use(m.Headers)
	return nil
}

func (m *Module) around(c *app.Context, next func(*app.Context) error) error {
	return next(c) // qui scrive Cache-Control sulla risposta
}
```

## 11. Permessi

Il modulo `authz` lega i permessi ai ruoli.

```go
var (
	TodosRead  = authz.Perm("todos:read")
	TodosWrite = authz.Perm("todos:write")
)

roles := authz.Roles{"member": {TodosRead, TodosWrite}}
access := authz.New(authz.Config[User]{Roles: roles, Role: func(u User) string { return u.Role }})

r := g.Group("").Use(access.Need(TodosRead))  // le op che leggono
w := g.Group("").Use(access.Need(TodosWrite)) // le op che scrivono
```

- `access` è un modulo: va nella stessa chiamata, `s.Modules(..., access)`.
- `access.Need(TodosRead)` è un plugin. Dà un 403 `PERMISSION_DENIED`, e MCP nasconde i tool che il chiamante non può usare.
- Le regole sulle righe stanno nel comando:

```go
var ErrNotTheOwner = problem.New(http.StatusForbidden, "NOT_THE_OWNER", "Only the owner can change this todo")

var canUpdate = authz.Rule("update", authz.Require(isOwner, ErrNotTheOwner))

func isOwner(u User, t Todo) bool { return t.Owner == u.ID }

// nel comando:
if err := canUpdate.Check(u, todo); err != nil {
	return Todo{}, err
}
```

- La riga di un'altra org è un 404: la query filtra per org, `t.db.Find(c, u.Org, id)`.

## 12. Conferma umana

Un'op chiede conferma a una persona, canale per canale.

```go
w.Handle("delete", todos.Delete).Delete("/{id}").CLI(channel.Confirm(askDelete)).
	Doc(app.Doc{Summary: "Delete a todo"})

func askDelete(in DeleteTodo) string { return fmt.Sprintf("Delete todo %s?", in.ID) }
```

- `.CLI(channel.Confirm(ask))` e `.MCP(channel.Confirm(ask))` si scelgono per canale. `ask` riceve l'input e restituisce la domanda. I metodi HTTP non prendono opzioni.
- CLI: chiede y/N. `--yes` salta la domanda negli script.
- MCP: il server risponde "needs confirmation" con una conferma firmata che scade. Il client chiede alla persona e ripete la chiamata con la conferma. Un client che non sa chiedere riceve un rifiuto.
- Il server non salva niente. La chiave della firma è `channel.MCPConfig{Secret: …}`.

## 13. Body e stream

```go
type ExportTodos struct{ User User }

func (t *Todos) Export(c *app.Ctx[ExportTodos]) iter.Seq2[Todo, error] {
	return t.db.All(c, c.Input.User.Org)
}

r.Handle("export", todos.Export).Get("/export").CLI().Doc(app.Doc{Summary: "Export todos"})
```

- Un comando che restituisce `iter.Seq2[T, error]` su HTTP scrive un array JSON elemento per elemento, sulla CLI una riga per elemento, e su MCP raccoglie tutto in un solo risultato.
- `body:"raw"` dà `[]byte` (tutto il body) o `io.Reader` (uno stream), come ``CSV io.Reader `body:"raw"` ``. Sulla CLI è stdin. Su MCP è una stringa base64.

## 14. Il piano

`todoapp --plan` stampa, per ogni op, i canali e la catena di plugin con file:riga, poi cosa espone ogni canale.

```txt
$ todoapp --plan
todos.list       GET /todos           cli mcp  read
  security       main.go:40
  observability  main.go:41
  session        main.go:45
  authz.need     main.go:47
todos.delete     DELETE /todos/{id}   cli      destructive
mcp: todos.list todos.get todos.create todos.update
```

`todoapp --plan --check` fallisce quando il piano è diverso da `plan.txt`. Serve in CI.

## 15. Test

`app.Call` prova il comando da solo, senza plugin: i campi dei plugin si riempiono a mano. `s.Handler()` con `httptest` prova le op montate con i loro plugin.

```go
alice := User{ID: "u1", Org: "acme", Role: "member"}
title := "Buy milk"
got, err := app.Call(todos.Update, UpdateTodo{User: alice, ID: "1", Title: &title})

srv := httptest.NewServer(s.Handler())
res, _ := http.Get(srv.URL + "/todos/1") // 401: manca il token
```

## 16. Tutto insieme

`main.go`:

```go
package main

import (
	"os"
	"strings"

	"github.com/gowuwu/gowuwu/app"
	"github.com/gowuwu/gowuwu/authz"
	"github.com/gowuwu/gowuwu/channel"
	"github.com/gowuwu/gowuwu/effect"
	"github.com/gowuwu/gowuwu/observability"
	"github.com/gowuwu/gowuwu/security"
)

type User struct{ ID, Org, Role string }

var session = &app.Plugin{
	Name: "session",
	Provide: app.Provide(func(c *app.Context) (User, error) {
		token := os.Getenv("TODOAPP_TOKEN")
		if r := c.Request(); r != nil {
			token = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		}
		if u, ok := verify(token); ok {
			return u, nil
		}
		return User{}, ErrUnauthenticated
	}),
	Doc: app.Doc{Errors: []error{ErrUnauthenticated}},
}

func main() {
	db := OpenDB()
	todos := NewTodos(db)
	roles := authz.Roles{"member": {TodosRead, TodosWrite}}
	access := authz.New(authz.Config[User]{Roles: roles, Role: func(u User) string { return u.Role }})

	s := app.New(app.WithHTTP(":8080"), app.WithCLI(), app.WithMCP(), app.WithCron())
	s.Modules(
		security.New(security.Config{CORS: security.CORS{Origins: []string{"https://todo.example"}}}),
		observability.New(observability.Config{Addr: ":9090", Ready: observability.Checks{"db": db.Ping}}),
		access,
	)

	g := s.Group("todos").Use(session)

	r := g.Group("").Use(access.Need(TodosRead))
	r.Handle("list", todos.List).Get("").CLI().MCP().Doc(app.Doc{Summary: "List todos"})
	r.Handle("get", todos.Get).Get("/{id}").CLI().MCP().
		Doc(app.Doc{Summary: "Get a todo", Errors: []error{ErrNotFound}})

	w := g.Group("").Use(access.Need(TodosWrite))
	w.Handle("create", todos.Create).Post("").CLI().MCP().Doc(app.Doc{Summary: "Create a todo"})
	w.Handle("update", todos.Update).Patch("/{id}").CLI().MCP().
		Doc(app.Doc{Summary: "Update a todo", Errors: []error{ErrNotFound, ErrNotTheOwner}})
	w.Handle("delete", todos.Delete).Delete("/{id}").CLI(channel.Confirm(askDelete)).
		Doc(app.Doc{Summary: "Delete a todo"})

	s.Group("jobs").Handle("remind", todos.Remind).Cron("0 8 * * *").
		Doc(app.Doc{Summary: "Remind owners of open todos", Effect: effect.Write})
	s.Run()
}
```

`todos.go`:

```go
package main

import (
	"fmt"
	"net/http"

	"github.com/gowuwu/gowuwu/app"
	"github.com/gowuwu/gowuwu/authz"
	"github.com/gowuwu/gowuwu/problem"
)

type Todo struct {
	ID    string `json:"id"`
	Owner string `json:"owner"`
	Title string `json:"title"`
}

var (
	TodosRead          = authz.Perm("todos:read")
	TodosWrite         = authz.Perm("todos:write")
	ErrNotFound        = problem.New(http.StatusNotFound, "TODO_NOT_FOUND", "Todo not found")
	ErrNotTheOwner     = problem.New(http.StatusForbidden, "NOT_THE_OWNER", "Only the owner can change this todo")
	ErrUnauthenticated = problem.New(http.StatusUnauthorized, "UNAUTHENTICATED", "Authentication required")
	canUpdate          = authz.Rule("update", authz.Require(isOwner, ErrNotTheOwner))
)

func isOwner(u User, t Todo) bool { return t.Owner == u.ID }

type Todos struct{ db *DB }

func NewTodos(db *DB) *Todos { return &Todos{db: db} }

type ListTodos struct {
	User  User
	Limit int `query:"limit" default:"20"`
}

func (t *Todos) List(c *app.Ctx[ListTodos]) ([]Todo, error) {
	return t.db.List(c, c.Input.User.Org, c.Input.Limit)
}

type GetTodo struct {
	User User
	ID   string `path:"id"`
}

func (t *Todos) Get(c *app.Ctx[GetTodo]) (Todo, error) {
	todo, ok := t.db.Find(c, c.Input.User.Org, c.Input.ID)
	if !ok {
		return Todo{}, ErrNotFound.Detail("no todo with id %q", c.Input.ID)
	}
	return todo, nil
}

type CreateTodo struct {
	User  User
	Title string `json:"title" validate:"required,max=200"`
}

func (in CreateTodo) Validate() error {
	if in.Title == "inbox" {
		return problem.Invalid("title", `"inbox" is reserved`)
	}
	return nil
}

func (t *Todos) Create(c *app.Ctx[CreateTodo]) (Todo, error) {
	return t.db.Insert(c, c.Input.User.Org, Todo{Owner: c.Input.User.ID, Title: c.Input.Title})
}

type UpdateTodo struct {
	User  User
	ID    string  `path:"id"`
	Title *string `json:"title"`
}

func (t *Todos) Update(c *app.Ctx[UpdateTodo]) (Todo, error) {
	todo, ok := t.db.Find(c, c.Input.User.Org, c.Input.ID)
	if !ok {
		return Todo{}, ErrNotFound.Detail("no todo with id %q", c.Input.ID)
	}
	if err := canUpdate.Check(c.Input.User, todo); err != nil {
		return Todo{}, err
	}
	if c.Input.Title != nil {
		todo.Title = *c.Input.Title
	}
	return todo, t.db.Save(c, todo)
}

type DeleteTodo struct {
	User User
	ID   string `path:"id"`
}

func askDelete(in DeleteTodo) string { return fmt.Sprintf("Delete todo %s?", in.ID) }

func (t *Todos) Delete(c *app.Ctx[DeleteTodo]) error {
	return t.db.Delete(c, c.Input.User.Org, c.Input.ID)
}

func (t *Todos) Remind(c *app.Ctx[app.NoInput]) error { return t.db.RemindOpen(c) }
```

`DB`, `OpenDB` e `verify` non compaiono qui.
