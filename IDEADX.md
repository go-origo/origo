# gowuwu

## Questo file

Questo file descrive gowuwu come se esistesse già.
Copre solo come si usa: la discussione sul design sta altrove.
Il codice non gira ancora.

gowuwu è un framework Go: scrivi un metodo e lo esponi su HTTP, CLI, MCP e cron.
Il core è `github.com/gowuwu/gowuwu` (leggero, senza dipendenze pesanti). I moduli per librerie esterne vivono in pacchetti separati con proprio `go.mod` sotto `github.com/gowuwu/contrib/...`.

Ogni sezione aggiunge un concetto alla stessa app di todo, il modulo `todoapp`.

## Architettura in 5 concetti (confini netti)

Ogni pezzo ha una sola responsabilità e non può fare il lavoro di un altro:

| Concetto | Responsabilità | Cosa NON fa |
| --- | --- | --- |
| **Comando** | Pura logica di dominio (`func(*app.Ctx[I]) ...`) su una struct/service normale | Non conosce canali, non ha lifecycle del server |
| **Canale** | Trasporto (`HTTP`, `CLI`, `MCP`, `Cron`) acceso sul server | Non contiene logica di dominio |
| **Op** | Collega un Comando ai suoi Canali e Plugin nel `main` | Non si registra fuori dal `main` |
| **Plugin** | Logica **per-richiesta** (`Provide`, `Guard`, `Visible`, `Around`) | Non ha `Start`/`Stop`, non apre porte, non monta route fuori dalle op |
| **Modulo** | Sottosistema con **lifecycle del processo** (`Start`/`Stop`) o **route HTTP proprie** fuori dalle op | Non definisce comandi di dominio; se un componente agisce solo sulle richieste, è un Plugin |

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
	s := app.New("todoapp").HTTP(":8080").CLI().MCP()
	s.Run()
}
```

- `app.New(name)` prende il nome dell'app (usato da `--help`, OpenAPI, MCP e tracing). I canali sono spenti di default e si accendono con il builder: `.HTTP(addr)`, `.CLI()`, `.MCP(...)`, `.Cron()`.
- Un'app solo CLI o solo MCP non chiama `.HTTP(...)`: la porta HTTP non è mai obbligatoria.
- `s.Build() (*app.Built, error)` controlla tutto (tag, route, nomi, plugin, segreti, moduli) ed esegue `Setup` sui moduli.
- `s.Run()` chiama `Build()`, stampa tutti gli errori e non parte se qualcosa non va. SIGTERM chiude il server in modo pulito.
- I moduli avviano `Start`/`Stop` solo nelle modalità server (`serve` e `cron`), mai nelle invocazioni one-shot (`cli`, `mcp` su stdio, `--plan`). Su `cli` e `mcp` stdio i log vanno su `stderr`, così `stdout` resta pulito per JSON e JSON-RPC.

## 3. Le op

Un'op collega un comando ai canali. Nel main, tra `app.New` e `s.Run`:

```go
db := OpenDB()
todos := NewTodos(db)
g := s.Group("todos")
app.Get(g, "list", "", todos.List).CLI().MCP().Doc(app.Doc{Summary: "List todos"})
```

- Per le op HTTP standard (`func(*app.Ctx[I]) (O, error)`) ci sono gli shorthand tipati a compile-time: `app.Get`, `app.Post`, `app.Put`, `app.Patch`, `app.Delete` (prendono `g, name, path, fn`).
- Per tutti gli altri casi (op senza HTTP come cron/CLI-only, comandi senza output o in streaming) ci sono le tre primitive generiche:
  - `app.Handle(g, name, fn)` per `func(*app.Ctx[I]) (O, error)`
  - `app.HandleVoid(g, name, fn)` per `func(*app.Ctx[I]) error`
  - `app.HandleStream(g, name, fn)` per `func(*app.Ctx[I]) iter.Seq2[O, error]`
- Il nome si scrive sempre in modo esplicito (così un refactor del metodo Go non rompe i client). Il nome completo è `todos.list`: è l'operationId, il comando CLI `todoapp todos list` e il tool MCP `todos.list`.
- Su `Handle`/`HandleVoid`/`HandleStream`, i metodi `.Get(path)`, `.Post(path)`, `.Put(path)`, `.Patch(path)` e `.Delete(path)` espongono l'op su HTTP.
- `.CLI(...)`, `.MCP(...)` e `.Cron(spec)` aggiungono gli altri canali.
- `.MaxBody(bytes)` imposta il limite del body HTTP per l'op (default 1 MiB; oltre il limite risponde 413).
- I canali si scrivono solo qui, nel main. Un'op senza canali è un errore di boot.
- `.Doc` si scrive sempre. La leggono `--help` della CLI, la descrizione del tool MCP, il piano e il modulo `openapi` se c'è.
- Ogni op ha un effetto del package `effect`: `effect.Read`, `effect.Write` o `effect.Destructive`. Deriva dal metodo HTTP: GET è `effect.Read`, DELETE è `effect.Destructive`, gli altri sono `effect.Write`.
- Un'op senza HTTP scrive l'effetto nella doc: `app.Doc{Effect: effect.Write}`. MCP usa l'effetto per gli hint del tool.
- Un gruppo dà un prefisso al nome (`todos.`) e un prefisso al path (`/todos`). `g.With(plugins...)` crea una vista sullo stesso gruppo che aggiunge solo plugin, senza cambiare nome o path.

## 4. Come si usa

```txt
todoapp serve
todoapp cron
todoapp todos list
todoapp mcp
```

- `todoapp serve` avvia il server HTTP (e MCP su HTTP se configurato) insieme ai moduli.
- `todoapp cron` avvia lo scheduler dei cron come processo separato, così più repliche di `serve` non duplicano i job. (`todoapp serve --with-cron` li esegue insieme in sviluppo o su nodo singolo.)
- `todoapp todos list` esegue l'op e stampa il JSON su `stdout`.
- `todoapp mcp` è MCP su stdio. La voce in `.mcp.json` è `{"command": "todoapp", "args": ["mcp"]}`.
- `.MCP()` abilita solo stdio. `.MCP(channel.MCPConfig{Path: "/mcp", Secret: ...})` abilita sia stdio sia l'endpoint HTTP su `/mcp`; senza `Path`, abilita solo stdio con quella config.
- Su errore la CLI scrive `CODE: title: detail` su stderr ed esce con 1, o con 2 per input non valido.

## 5. Input

Ogni campo dell'input dice da dove arriva.

| Tag | Sorgente |
| --- | --- |
| `path` | un segmento del path |
| `query` | la query string |
| `header` | un header |
| `cookie` | un cookie (solo HTTP) |
| `form` | un campo di form (solo HTTP) |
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

app.Get(g, "get", "/{id}", todos.Get).CLI().MCP().Doc(app.Doc{Summary: "Get a todo"})
```

- `c.Input` è già letto e validato. `default:"20"` imposta un default. Il body scrive solo i campi `json`.
- Un puntatore `*T` è facoltativo e **non accetta `null`**: mandare `"title": null` su `*string` dà 422 (`code: "null"`).
- `opt.Nullable[T]` è facoltativo e accetta `null`: distingue assente (`!IsSet()`), `null` esplicito (`IsNull()`) e un valore (`IsSet() && !IsNull()`, `Value()`). Con ``Note opt.Nullable[string] `json:"note"` ``, `"note": null` cancella la nota e senza `note` resta com'è.

```go
type ListTodos struct {
	Limit int `query:"limit" default:"20"`
}

type UpdateTodo struct {
	ID    string               `path:"id"`
	Title *string              `json:"title" validate:"omitnil,min=1,max=200"`
	Note  opt.Nullable[string] `json:"note" validate:"omitempty,max=2000"`
}
```

- `List` ora prende `*app.Ctx[ListTodos]`.
- Un campo senza tag di tipo base (`string`, `int`…) è un errore di boot.
- Esporre su CLI o MCP un comando che usa tag solo HTTP (`cookie`, `form`) è un errore di boot.
- Sulla CLI i campi `path` diventano argomenti posizionali (nell'ordine in cui compaiono nel path HTTP, o nell'ordine dei campi se non c'è HTTP) e gli altri diventano `--flag`: `todoapp todos update 1 --title "Buy milk"`. Per ogni `opt.Nullable[T]` esiste anche `--clear-<flag>` (es. `--clear-note`) per inviare `null`. Su MCP tutto è un solo oggetto JSON.

## 6. Errori e risposte

Gli errori vengono dal package `problem` (RFC 9457).

```go
var ErrNotFound = problem.New(http.StatusNotFound, "TODO_NOT_FOUND", "Todo not found")

// quando la todo non c'è:
return Todo{}, ErrNotFound.Detail("no todo with id %q", c.Input.ID)
```

- `errors.Is(err, ErrNotFound)` funziona anche dopo `.Detail(...)` o `.With(...)`.
- `Doc{Errors: []error{ErrNotFound}}` elenca gli errori dell'op per `--help`, MCP e OpenAPI.
- `problem.Typed[T]` aggiunge un payload tipato. Con `type Quota struct{ Max int }` e `var ErrTooMany = problem.Typed[Quota](http.StatusTooManyRequests, "TOO_MANY_TODOS", "Too many todos")`, il comando fa `return Todo{}, ErrTooMany.With(Quota{Max: 500})`.
- `.ProblemBase(url)` sul server imposta la base di `type`.

| Canale | Cosa succede con un errore |
| --- | --- |
| HTTP | `application/problem+json` |
| CLI | stderr più un exit code |
| MCP | un risultato `isError` con il JSON del problem |

- Gli status HTTP di successo di default sono 200, 201 per POST e 204 quando il comando restituisce solo `error`. Gli errori sono sempre in inglese.
- Quando un comando deve scegliere uno status diverso o fare un redirect, restituisce `app.Response[T]`:
  - `app.OK(v)` forza 200 (utile per azioni `POST` come import o search);
  - `app.Status(http.StatusAccepted, v)` imposta uno status esplicito;
  - `app.SeeOther(location, v)` risponde 303 con `Location` (es. dopo un form HTML).
  Su CLI e MCP `app.Response[T]` si scompatta nel valore `v`.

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

- I tag `validate` usano le parole del validator go-playground. Su `opt.Nullable[T]` il framework estrae il valore interno prima di validarlo (e salta se assente o `null`).
- `Validate` è opzionale e gira dopo i tag. Valgono entrambi.
- Gli errori escono come 422. `problem.Invalid(field, msg)` lega l'errore a un campo.
- Le regole dei tag compaiono in `--help`, nello schema MCP e nella spec OpenAPI (con il modulo `openapi`).

## 8. Cron

Un'op con `.Cron` gira a orario nel processo `todoapp cron`. Il canale si accende con `.Cron()` sul builder del server.

```go
func (t *Todos) Remind(c *app.Ctx[app.NoInput]) error { return t.db.RemindOpen(c) }

app.HandleVoid(s.Group("jobs"), "remind", todos.Remind).Cron("0 8 * * *").
	Doc(app.Doc{Summary: "Remind owners of open todos", Effect: effect.Write})
```

- Il comando non ha input utente: usa `app.NoInput` e prende il resto dalla sua struct, come `t.db`.

## 9. Plugin

Un plugin lavora **solo sulle richieste**, prima e intorno al comando. Non ha `Start`/`Stop` né route proprie. È un valore `*app.Plugin`. Questo dà l'utente corrente:

```go
type User struct{ ID, Org, Role string }

var ErrUnauthenticated = problem.New(http.StatusUnauthorized, "UNAUTHENTICATED", "Authentication required")

var session = &app.Plugin{
	Name: "session",
	Provide: app.Provide(func(c *app.Context) (User, error) {
		var token string
		if r := c.Request(); r != nil {
			var ok bool
			token, ok = strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			if !ok {
				return User{}, ErrUnauthenticated
			}
		} else {
			token = os.Getenv("TODOAPP_TOKEN")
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
- Su `c *app.Context` sono disponibili:
  - `c.Request()` (`*http.Request`, nil su CLI, cron e MCP stdio);
  - `c.ResponseHeader()` (`http.Header`, nil fuori da HTTP) e `c.SetCookie(*http.Cookie)`;
  - `c.Op()` (nome ed `Effect` dell'op corrente) e `c.Channel()` (`channel.Kind`);
  - `c.Log()` e `c.WithLogger(l)` per arricchire il logger per i plugin e il comando a valle.
- I campi di `app.Plugin` sono `Name`, `Channels`, `Provide`, `Guard`, `Visible`, `Around` e `Doc`. `Channels` è un `[]channel.Kind` (`channel.HTTP`, `channel.CLI`, `channel.MCP`, `channel.Cron`); di default sono tutti.
- `Provide` è `app.Provide(f)` (per tipo) o `app.ProvideNamed(name, f)` (per nome, referenziato con `plugin:"<plugin>.<name>"`). `f` riceve `c` e anche valori di altri plugin: `func(c *app.Context, u User) (Org, error)`. Le firme e le dipendenze si controllano al boot; due plugin nella stessa catena non possono fornire lo stesso tipo o lo stesso nome.
- `Guard` è `app.Guard(f)`, un controllo che riceve `c` ed eventuali valori di plugin (`func(c *app.Context, o Org) error`) e rifiuta con un problem.
- `Visible` è opzionale (`app.Visible(f)`, stessa firma di `Guard` ma restituisce `bool`): MCP `tools/list` esegue la catena `Provide` una volta per il chiamante e nasconde i tool per cui un `Visible` restituisce `false`, senza eseguire `Around` né il comando.
- `Around` è `func(c *app.Context, next func(*app.Context) error) error`. Avvolge il resto: serve per header di risposta, trace, tempi e tutto ciò che accade dopo il comando.
- Un plugin gira solo dove lo metti: `s.Use(...)` sull'app, `g.Use(...)` o `g.With(...)` su un gruppo, `.Use(...)` su un'op. L'ordine è quello scritto: app, gruppo, op.
- Un'op che non vuole un plugin sta in un gruppo senza quel plugin.
- Un campo che chiede un tipo o un `plugin:"..."` che nessun plugin della catena dà è un errore di boot. Un'op che funziona senza utente non usa `session`.
- I plugin girano e solo dopo si legge il body: senza token la risposta è 401, non 422.

Plugin pronti nel core (stdlib pura, zero dipendenze esterne):

- **`security`**: `security.Headers(cfg)` (header di sicurezza, CORS, CSRF) da montare con `s.Use(...)`, e `security.RateLimit(rate)` da montare sui gruppi che lo vogliono (così webhook o endpoint interni non ereditano limiti non voluti).
- **`authz`**: `access := authz.New(...)` produce i plugin `access.Need(perm)`.

Un plugin riutilizzabile si scrive come semplice funzione che restituisce `*app.Plugin`:

```go
package cachectl

import (
	"fmt"

	"github.com/gowuwu/gowuwu/app"
	"github.com/gowuwu/gowuwu/channel"
)

func NoStore() *app.Plugin { return MaxAge(0) }

func MaxAge(seconds int) *app.Plugin {
	value := "no-store"
	if seconds > 0 {
		value = fmt.Sprintf("public, max-age=%d", seconds)
	}
	return &app.Plugin{
		Name:     "cachectl",
		Channels: []channel.Kind{channel.HTTP},
		Around: func(c *app.Context, next func(*app.Context) error) error {
			if h := c.ResponseHeader(); h != nil {
				h.Set("Cache-Control", value)
			}
			return next(c)
		},
	}
}
```

## 10. Moduli ed ecosistema

Un **modulo** è un sottosistema che possiede un **lifecycle del processo** (`Start(ctx) error`, `Stop(ctx) error`) o **route HTTP proprie** fuori dalle op (montate in `Setup(s *app.Server) error`). Non espone comandi di dominio: per la logica di dominio si scrive una struct/service normale (es. `cleanup.New(...)`), per la logica per-richiesta si scrive un Plugin.

Il core (`github.com/gowuwu/gowuwu`) resta leggero. I moduli che incapsulano librerie esterne vivono in moduli Go separati sotto `github.com/gowuwu/contrib/...` (ciascuno con il proprio `go.mod`, così importi solo ciò che usi):

- **`github.com/gowuwu/contrib/observability`**: installa il tracing OpenTelemetry e serve `/livez`, `/readyz` e `/metrics` Prometheus sulla sua porta (solo in modalità server).
- **`github.com/gowuwu/contrib/openapi`**: serve `/openapi.json` e la UI (`/docs`).
- Altri adapter per librerie famose (es. `contrib/redis`, `contrib/jwt`, `contrib/pgx`) seguono la stessa struttura.

```go
s.Modules(
	observability.New(observability.Config{Addr: ":9090", Ready: observability.Checks{"db": db.Ping}}),
	openapi.New(openapi.Config{UI: "/docs"}),
)
```

- `s.Modules(a, b, c)` esegue `Setup` nell'ordine scritto: i plugin che un modulo installa via `s.Use` in `Setup` (come il tracing di `observability`) precedono gli `s.Use(...)` scritti dopo nel main. `Start` segue lo stesso ordine; `Stop` gira al contrario.
- Mettere `s.Modules(observability, ...)` prima di `s.Use(security.Headers(...))` fa sì che il tracing veda anche i rifiuti CORS/CSRF e i 429 del rate limit.

Un modulo dell'app (con route propria e `Start`/`Stop`) si scrive così:

```go
package status

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/gowuwu/gowuwu/app"
)

type Module struct {
	version string
	started atomic.Int64
}

func New(version string) *Module { return &Module{version: version} }

func (m *Module) Setup(s *app.Server) error {
	if m.version == "" {
		return errors.New("status: version is required")
	}
	s.HandleHTTP("GET /status", m.serve)
	return nil
}

func (m *Module) Start(ctx context.Context) error {
	m.started.Store(time.Now().UTC().Unix())
	return nil
}

func (m *Module) Stop(ctx context.Context) error {
	m.started.Store(0)
	return nil
}

func (m *Module) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"version": m.version,
		"started": m.started.Load(),
	})
}
```

## 11. Permessi

Il package `authz` lega i permessi ai ruoli e produce plugin `Need`. Non è un modulo (non ha lifecycle né route).

```go
var (
	TodosRead  = authz.Perm("todos:read")
	TodosWrite = authz.Perm("todos:write")
)

roles := authz.Roles{"member": {TodosRead, TodosWrite}}
access := authz.New(authz.Config[User]{Roles: roles, Role: func(u User) string { return u.Role }})

r := g.With(access.Need(TodosRead))  // le op che leggono
w := g.With(access.Need(TodosWrite)) // le op che scrivono
```

- `access.Need(TodosRead)` è un plugin con `Guard` (403 `PERMISSION_DENIED`) e `Visible` (MCP `tools/list` nasconde i tool che il chiamante non può usare).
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
app.HandleVoid(w, "delete", todos.Delete).Delete("/{id}").CLI(channel.Confirm(askDelete)).
	Doc(app.Doc{Summary: "Delete a todo"})

func askDelete(in DeleteTodo) string { return fmt.Sprintf("Delete todo %s?", in.ID) }
```

- `.CLI(channel.Confirm(ask))` e `.MCP(channel.Confirm(ask))` si scelgono per canale. `ask` riceve `I` (controllato a compile-time) e restituisce la domanda. I metodi HTTP non prendono opzioni.
- CLI: chiede y/N. `--yes` salta la domanda negli script.
- MCP: il server risponde "needs confirmation" con un token firmato che lega `(op, chiamante, hash canonico dell'input, nonce, scadenza)` (TTL default 5 minuti). Il client chiede alla persona e ripete la chiamata con il token. Un client che non sa chiedere riceve un rifiuto.
- La chiave della firma è `channel.MCPConfig{Secret: …}` ed è **obbligatoria al boot** se almeno un'op ha `.MCP(channel.Confirm(...))`.
- Ogni token vale **una volta sola**: di default il server tiene i nonce consumati in una cache in-memory limitata; su più repliche si passa `ConfirmStore` in `channel.MCPConfig` (es. da `contrib/redis`).
- Un'op con `io.Reader` (`body:"raw"`) non può usare `channel.Confirm` (errore di boot: lo stream si legge una volta sola).

## 13. Body e stream

```go
type ExportTodos struct{ User User }

func (t *Todos) Export(c *app.Ctx[ExportTodos]) iter.Seq2[Todo, error] {
	return t.db.All(c, c.Input.User.Org)
}

app.HandleStream(r, "export", todos.Export).Get("/export").CLI().Doc(app.Doc{Summary: "Export todos"})
```

- Un comando che restituisce `iter.Seq2[T, error]`:
  - su **HTTP** risponde `application/x-ndjson`, una riga JSON per elemento, con flush incrementale. Se l'errore avviene prima del primo elemento, risponde con lo status del problem e `application/problem+json`; se avviene a metà stream, scrive come ultima riga il JSON del problem e chiude lo stream;
  - sulla **CLI** scrive una riga JSON per elemento (NDJSON);
  - su **MCP** raccoglie gli elementi in un solo risultato (o `isError` con il problem).
- `body:"raw"` dà `[]byte` (tutto il body, entro `MaxBody`) o `io.Reader` (uno stream), come ``CSV io.Reader `body:"raw"` ``. Sulla CLI è stdin. Su MCP è una stringa base64.

## 14. Il piano

`todoapp --plan` stampa, per ogni op, i canali e la catena di plugin con file:riga, poi cosa espone ogni canale.

```txt
$ todoapp --plan
todos.list       GET /todos           cli mcp  read
  observability  main.go:40
  security       main.go:44
  session        main.go:47
  authz.need     main.go:49
todos.delete     DELETE /todos/{id}   cli!     destructive
mcp: todos.list todos.get todos.create todos.update
```

`todoapp --plan --check` fallisce quando il piano è diverso da `plan.txt`. Serve in CI.

## 15. Test

`app.Call` (insieme a `app.CallVoid` e `app.CallStream`) prova il comando da solo, senza plugin: i campi si riempiono a mano. `s.Build()` + `b.Handler()` con `httptest` prova le op montate con i loro plugin senza avviare cron o porte di osservabilità.

```go
alice := User{ID: "u1", Org: "acme", Role: "member"}
title := "Buy milk"
got, err := app.Call(todos.Update, UpdateTodo{User: alice, ID: "1", Title: &title})

b, err := s.Build()
srv := httptest.NewServer(b.Handler())
res, _ := http.Get(srv.URL + "/todos/1") // 401: manca il token
```

## 16. Tutto insieme

`main.go`:

```go
package main

import (
	"os"
	"strings"

	"github.com/gowuwu/contrib/observability"
	"github.com/gowuwu/gowuwu/app"
	"github.com/gowuwu/gowuwu/authz"
	"github.com/gowuwu/gowuwu/channel"
	"github.com/gowuwu/gowuwu/effect"
	"github.com/gowuwu/gowuwu/security"
)

type User struct{ ID, Org, Role string }

var session = &app.Plugin{
	Name: "session",
	Provide: app.Provide(func(c *app.Context) (User, error) {
		var token string
		if r := c.Request(); r != nil {
			var ok bool
			token, ok = strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			if !ok {
				return User{}, ErrUnauthenticated
			}
		} else {
			token = os.Getenv("TODOAPP_TOKEN")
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

	s := app.New("todoapp").HTTP(":8080").CLI().MCP().Cron()
	s.Modules(
		observability.New(observability.Config{Addr: ":9090", Ready: observability.Checks{"db": db.Ping}}),
	)
	s.Use(
		security.Headers(security.Config{CORS: security.CORS{Origins: []string{"https://todo.example"}}}),
	)

	g := s.Group("todos").Use(
		security.RateLimit(security.Rate{PerMinute: 120}),
		session,
	)

	r := g.With(access.Need(TodosRead))
	app.Get(r, "list", "", todos.List).CLI().MCP().Doc(app.Doc{Summary: "List todos"})
	app.Get(r, "get", "/{id}", todos.Get).CLI().MCP().
		Doc(app.Doc{Summary: "Get a todo", Errors: []error{ErrNotFound}})

	w := g.With(access.Need(TodosWrite))
	app.Post(w, "create", "", todos.Create).CLI().MCP().Doc(app.Doc{Summary: "Create a todo"})
	app.Patch(w, "update", "/{id}", todos.Update).CLI().MCP().
		Doc(app.Doc{Summary: "Update a todo", Errors: []error{ErrNotFound, ErrNotTheOwner}})
	app.HandleVoid(w, "delete", todos.Delete).Delete("/{id}").CLI(channel.Confirm(askDelete)).
		Doc(app.Doc{Summary: "Delete a todo"})

	app.HandleVoid(s.Group("jobs"), "remind", todos.Remind).Cron("0 8 * * *").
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
	Title *string `json:"title" validate:"omitnil,min=1,max=200"`
}

func (in UpdateTodo) Validate() error {
	if in.Title != nil && *in.Title == "inbox" {
		return problem.Invalid("title", `"inbox" is reserved`)
	}
	return nil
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
