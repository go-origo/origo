# gowuwu

## Questo file

Questo file descrive gowuwu come se esistesse già: solo come si usa, con il codice.
Ogni sezione aggiunge una cosa alla stessa app di todo. Il framework non è ancora scritto.

gowuwu esegue i tuoi comandi Go e li collega ai canali che scegli: HTTP, CLI, MCP, cron e quelli della community.

- **Nel core:** comandi, estensioni, validazione, errori e schemi. Il core non conosce nessun canale, nemmeno HTTP.
- **In pacchetti ufficiali a parte:** i canali `web` (HTTP e OpenAPI), `cli`, `mcp` e `cron`, più `security` e `observability`. Sono estensioni come le tue e usano la stessa API pubblica.

Serve Go 1.27.

## 1. Il primo comando

```go
package main

import (
	"context"
	"fmt"
	"log"

	"github.com/gowuwu/gowuwu"
)

type Hello struct {
	Name string `validate:"required"`
}

func hello(c *gowuwu.Ctx[Hello]) (string, error) { return "hello " + c.In.Name, nil }

func main() {
	app := gowuwu.New()
	app.Add(hello)
	if err := app.Build(); err != nil {
		log.Fatal(err)
	}

	fmt.Println(app.Call(context.Background(), hello, Hello{Name: "Ada"})) // hello Ada <nil>
}
```

- Un comando ha sempre questa forma: `func(c *gowuwu.Ctx[Input]) (Output, error)`. `c` è anche un `context.Context`.
- `app.Add` registra il comando. Da solo non lo espone: lo può eseguire solo il codice.
- `app.Build` controlla tutta l'app e la blocca. Restituisce tutti gli errori insieme, quasi sempre con file e riga.

Di solito un comando è un metodo, e le dipendenze sono i campi della struct. `DB` è codice dell'app.

```go
type Todos struct{ db *DB }

func (t *Todos) Cleanup(c *gowuwu.Ctx[gowuwu.NoInput]) (gowuwu.NoOutput, error) {
	return nil, t.db.DeleteDone(c)
}
```

Il nome viene dal metodo: `Todos.Cleanup` diventa `todos.cleanup`. `.Name("...")` lo cambia. Una funzione anonima deve avere `.Name`.

## 2. Chiamare un comando dal codice

```go
todo, err := app.Call(ctx, todos.Create, NewTodo{Title: "Milk"})
_, err = app.Call(ctx, todos.Cleanup, nil) // senza input e senza output
```

- `Call` applica validazione, regole e valori delle estensioni, anche se il comando non ha canali.
- Input e output sono tipizzati: se sbagli, non compila.
- Si usa dopo `Build`. `app.Run()` e `app.Handler()` lo chiamano da soli. Prima di `Build` restituisce un errore.
- Il metodo chiamato deve appartenere alla stessa istanza passata ad `Add`.
- Usa un metodo con receiver puntatore, come `func (t *Todos)`. Una funzione anonima, un metodo con receiver valore o un metodo preso da un'interfaccia vanno tenuti in una variabile, da passare sia ad `Add` sia a `Call`.
- Se il metodo è registrato più volte con istanze diverse, `Call` riconosce quella giusta. Se la stessa istanza è in più gruppi, chiamalo dal gruppo: `admin.Call(...)`. Se la scelta è ambigua, `Call` restituisce un errore.

Un comando non può chiamare un altro comando: `Call` con il suo context restituisce un errore. Il codice in comune va in una normale funzione:

```go
func (t *Todos) Create(c *gowuwu.Ctx[NewTodo]) (Todo, error) {
	return t.add(c, c.In.Title)
}

func (t *Todos) Import(c *gowuwu.Ctx[TitleList]) (int, error) {
	for n, title := range c.In.Titles {
		if _, err := t.add(c, title); err != nil {
			return n, err
		}
	}
	return len(c.In.Titles), nil
}
```

## 3. Input e output

L'input è una struct, già letta e validata in `c.In`.

```go
type EditTodo struct {
	ID    int    `validate:"required"`
	Title string `validate:"required,max=100"`
	Done  bool
}

func (t *Todos) Update(c *gowuwu.Ctx[EditTodo]) (Todo, error) {
	return t.db.Update(c, c.In.ID, c.In.Title, c.In.Done)
}
```

- Nel JSON `DueAt` diventa `dueAt`. Il tag `json` cambia il nome.
- Un puntatore distingue un campo che manca dal valore zero.
- Un campo sconosciuto nel JSON è un errore.

La forma del comando non cambia mai. Cambia solo il tipo di output:

| Output | Significato |
| --- | --- |
| `Todo`, `[]Todo`, `string`… | un risultato |
| `gowuwu.NoOutput`, con `return nil, err` | nessun risultato |
| `gowuwu.Stream[Todo]` | più risultati, uno alla volta |

```go
func (t *Todos) Export(c *gowuwu.Ctx[gowuwu.NoInput]) (gowuwu.Stream[Todo], error) {
	return t.db.All(c)
}

todos, err := app.Call(ctx, t.Export, nil)
if err != nil {
	return err
}
for todo, err := range todos {
	// controlla anche questo err
}
```

`gowuwu.Stream[T]` è `iter.Seq2[T, error]`. Gli errori possono arrivare da `Call` o dal ciclo.

## 4. Errori e validazione

Un errore si dichiara una volta e vale per ogni canale.

```go
var ErrNotFound = gowuwu.NotFound("todo not found")
```

- Ci sono `Invalid`, `Unauthenticated`, `Forbidden`, `NotFound`, `Conflict`, `Limited`, `Unavailable` e `Timeout`.
- Il comando lo restituisce come un normale `error`: `return Todo{}, ErrNotFound`.
- `.Errors(ErrNotFound)`, su un comando o su un gruppo, lo aggiunge alla documentazione. Gli errori delle estensioni come `.SignedIn()` si documentano da soli, e `web` aggiunge quelli dell'input.
- I canali nascondono i dettagli di ogni altro errore o panic. `app.Call` invece restituisce l'errore originale.

I tag di validazione sono quelli di `go-playground/validator`. `InTransform` è facoltativo, gira prima dei tag e può sia cambiare l'input sia rifiutarlo.

```go
type NewTodo struct {
	Title string `validate:"required,max=100"`
}

func (in *NewTodo) InTransform(ctx context.Context) error {
	in.Title = strings.TrimSpace(in.Title)
	return nil
}
```

Se l'input non è valido, l'errore elenca i campi sbagliati.

## 5. Estensioni e canali

Dichiara un tipo `App` e aggiungi una riga per ogni pacchetto. Ogni riga attiva il pacchetto e aggiunge i suoi metodi alla catena. Al posto di `gowuwu.New()` usa `gowuwu.NewApp[App]()`.

```go
type App struct {
	gowuwu.App[App]
	web.Routes[App]      // .Get, .Post, .Path, .Status…
	cli.CommandLine[App] // .CLI
	mcp.Tools[App]       // .MCP
	cron.Jobs[App]       // .Cron
}

app := gowuwu.NewApp[App](web.Config{Addr: ":8080"})

app.Add(todos.Reindex)                         // solo app.Call
app.Add(todos.Cleanup).CLI().Cron("0 3 * * *") // CLI e cron, senza HTTP
app.Add(todos.Create).Post("/todos").CLI()     // HTTP e CLI
```

- Un canale non espone niente finché non lo colleghi a un comando.
- Si può collegare anche più tardi: `app.Command("todos.reindex").CLI()`.
- Se togli `cron.Jobs[App]`, `.Cron` non compila più.
- `App` può contenere solo estensioni. Le dipendenze vanno nelle struct dei comandi.
- Con il solo HTTP basta `web.New()`, senza dichiarare `App`.

`app.Run()` avvia i canali collegati. Con degli argomenti, per esempio `todoapp todos list`, esegue un comando della CLI.

## 6. Configurare le estensioni

`App` dice quali estensioni usi. La configurazione si passa quando crei l'app:

```go
cfg, db := loadConfig(), OpenDB()

app := gowuwu.NewApp[App](
	web.Config{Addr: cfg.Addr},
	auth.Config{FindUser: db.FindUser},
)
```

- Un'estensione che usa solo i default non ha bisogno di configurazione.
- Se manca una configurazione obbligatoria, se la passi due volte o se nessuna estensione in `App` la usa, l'app non parte.
- Quello che può cambiare per un gruppo o per un comando si scrive nella catena, come `.Timeout(5 * time.Second)`.

## 7. Gruppi

Quello che metti su un gruppo vale per tutto quello che sta sotto, anche nei gruppi interni. Non vale mai per chi sta sopra o accanto.

```go
g := app.Group().Path("/todos").Timeout(5 * time.Second)
g.Add(todos.List).Get("")
g.Add(todos.Create).Post("").Status(201)

one := g.Group().Path("/{id}").Errors(ErrNotFound)
one.Add(todos.Get).Get("")
one.Add(todos.Delete).Delete("")
```

- Un gruppo del core è solo un insieme di comandi. I prefissi dei path vengono da `web`.
- L'ordine delle righe non decide quali comandi sono coperti: conta il gruppo.

## 8. HTTP

I metodi del pacchetto `web` sono `Get`, `Post`, `Put`, `Patch` e `Delete`.

| Campo dell'input | Da dove arriva |
| --- | --- |
| ha lo stesso nome di un `{parametro}` | path |
| gli altri, con GET e DELETE | query |
| gli altri, con POST, PUT e PATCH | body, JSON o form |

- Per cambiare la sorgente basta un tag: `path`, `query`, `header`, `cookie` o `body`. Per esempio ``Key string `header:"Idempotency-Key"` ``.
- Lo status è 200, oppure 204 senza output. `.Status(201)` lo cambia.
- Gli errori escono come `application/problem+json` (RFC 9457). `gowuwu.NotFound` diventa 404. Per uno status diverso si usa `gowuwu.Conflict("no credit left").With(web.Status(402))`.
- Uno stream manda una riga JSON per elemento, oppure SSE se il client lo chiede. Se il primo elemento è un errore, la risposta ha il suo status. Se l'errore arriva dopo, le righe JSON si interrompono con un errore di connessione e SSE manda un evento di errore.
- Se un `{parametro}` non ha un campo, o ne ha due possibili, l'app non parte. Non parte nemmeno se lo stesso input prende l'ID dal path in una rotta e dalla query o dal body in un'altra.

**OpenAPI** è su `/openapi.json` e viene dal codice: nomi, input, output, status, regole ed errori.

- `.Doc("...")` aggiunge una descrizione, usata anche dagli altri canali.
- `web.Config{Title: "Todo", Version: "1.0.0"}` imposta titolo e versione. `OpenAPI` cambia il percorso e `NoOpenAPI: true` lo spegne.
- `app.Spec()` restituisce il documento senza aprire porte.

**net/http:**

- `app.Handler()` restituisce un normale `http.Handler`, senza aprire porte.
- `app.Handle("POST /form", handler)` aggiunge un tuo handler, protetto dalle regole che ha sopra. Può usare `app.Call(r.Context(), ...)`, e il comando usa lo stesso utente della richiesta. Con `gowuwu.Stop(r.Context(), err)` risponde con lo stesso errore che darebbe il comando.
- `app.Mount("POST /mcp", handler)` aggiunge l'endpoint di un altro canale. Le regole girano una sola volta, su ogni comando che l'endpoint esegue.
- `g.Middleware(m)` aggiunge un normale middleware `net/http`.

## 9. CLI, MCP e cron

```go
app.Add(todos.Update).Put("/todos/{id}").CLI().MCP()
app.Add(todos.List).Get("/todos").MCP(mcp.ReadOnly)
app.Add(todos.Cleanup).Cron("0 3 * * *")

app.Mount("POST /mcp", app.MCPHandler()) // MCP anche su HTTP
```

- **CLI:** `todoapp todos update --id 1 --title Milk`, oppure `todoapp todos update 1 Milk`. I dati come gli header si passano prima del comando: `--meta Authorization=ada`.
- **MCP:** `todoapp mcp` usa stdio. Per HTTP si monta `app.MCPHandler()`. Uno stream non può diventare un tool.
- **Cron:** accetta uno o più orari. Un comando con input obbligatorio blocca l'avvio.

## 10. Scrivere un'estensione

Plugin e moduli sono la stessa cosa: un'**estensione**, cioè una funzione che riceve un gruppo. Può aggiungere tutto quello che aggiungi tu.

```go
func logCalls(g *gowuwu.Group) {
	g.Each(func(cmd *gowuwu.Command) error {
		cmd.Wrap(func(c *gowuwu.Call, next gowuwu.Next) error {
			start := time.Now()
			err := next(c)
			slog.Info(cmd.Name, "channel", c.Channel(), "took", time.Since(start), "err", err)
			return err
		})
		return nil
	})
}

app.Use(logCalls)         // tutta l'app
app.Group().Use(logCalls) // oppure solo un gruppo
```

| Metodo | Cosa fa per tutto quello che sta sotto |
| --- | --- |
| `Wrap` | aggiunge una regola intorno a ogni comando, su ogni canale e con `Call`. Negli stream `next` torna dopo l'ultimo elemento |
| `Each` | vede ogni comando e può cambiarlo. Prima girano quelli più esterni |
| `Ready` | gira alla fine di `Build`, quando i comandi sono definitivi |
| `Start` | gira con l'app e si ferma quando il suo context finisce |
| `Add`, `Group`, `Use`… | aggiungono altro, come nell'app |

- Le regole `Wrap` si sommano sempre. Una più interna non sostituisce quelle sopra. Chi non chiama `next` ferma il comando.
- Dentro un'estensione, `*gowuwu.Group` non ha i metodi aggiunti dai pacchetti. Una funzione dell'app che li usa riceve `*App`.

## 11. Aggiungere metodi alla catena e al comando

Un pacchetto può aggiungere metodi alla catena, come `.SignedIn()`, e metodi da usare nei comandi, come `c.Ext().MustUser()`. `auth` è un pacchetto di esempio.

`auth/auth.go`:

```go
package auth

import (
	"context"
	"errors"

	"github.com/gowuwu/gowuwu"
)

type User struct{ Name string }

var (
	ErrSignIn   = gowuwu.Unauthenticated("sign in first")
	errNoConfig = errors.New("auth: add auth.Auth[App] to App and auth.Config to NewApp")
)

type Config struct {
	FindUser func(ctx context.Context, token string) (User, error)
}

type Auth[S any] struct{ gowuwu.Ext[S] }

// Metodo della catena: il receiver è un puntatore.
func (a *Auth[S]) SignedIn() *S { return a.Set(signedIn{}) }

// Metodi di c.Ext(): il receiver è un valore.
func (a Auth[S]) User() (User, error) { return user.Get(a.Ctx()) }
func (a Auth[S]) MustUser() User      { return user.Must(a.Ctx()) }

// Per i pacchetti che non conoscono App, e per i test.
func MustUser(ctx context.Context) User                    { return user.Must(ctx) }
func WithUser(ctx context.Context, u User) context.Context { return user.With(ctx, u) }

type signedIn struct{}

// user si calcola solo quando serve, di norma una volta per chiamata.
var user = gowuwu.NewValue(func(c *gowuwu.Call) (User, error) {
	token := c.Meta("Authorization")
	if token == "" {
		return User{}, ErrSignIn
	}
	cfg, ok := c.Find[Config]()
	if !ok {
		return User{}, errNoConfig
	}
	return cfg.FindUser(c, token)
})

// Extend è l'estensione: gira appena l'app viene creata.
func (*Auth[S]) Extend(app *gowuwu.Group) {
	cfg, _ := app.Config[Config]()
	if cfg.FindUser == nil {
		app.Fail("needs auth.Config{FindUser: ...}")
		return
	}
	app.Set(cfg)
	app.Each(func(cmd *gowuwu.Command) error {
		if _, ok := cmd.Find[signedIn](); ok {
			cmd.Errors = append(cmd.Errors, ErrSignIn) // anche in OpenAPI
			cmd.Wrap(func(c *gowuwu.Call, next gowuwu.Next) error { MustUser(c); return next(c) })
		}
		return nil
	})
}
```

L'app dichiara `Ctx` una volta sola. Non cambia quando aggiungi un'estensione:

```go
type Ctx[In any] = gowuwu.AppCtx[App, In]

func (t *Todos) Create(c *Ctx[NewTodo]) (Todo, error) {
	return t.add(c, c.In.Title, c.Ext().MustUser())
}
```

- `User()` restituisce anche l'errore. `MustUser()` ferma il comando con quell'errore, e le regole intorno lo ricevono come un normale `error`.
- `c.Ext()` contiene solo i metodi delle estensioni in `App`. Se togli `auth.Auth[App]`, `c.Ext().MustUser()` non compila.
- Se il comando usa delle goroutine, leggi l'utente prima di avviarle.
- `a.Set` salva un'impostazione, e vince quella più vicina. `a.SetCommand` vale solo su un comando. Scriverla due volte nello stesso punto blocca l'avvio.
- Se due pacchetti aggiungono lo stesso metodo, usarlo non compila. Per scegliere si scrive quel metodo su `App`.

**Dove mettere `App` e `Ctx`.** Se l'app ha un solo pacchetto, possono stare in qualsiasi file. Se i comandi stanno in altri pacchetti, vanno in un pacchetto a parte, così gli import non diventano ciclici:

```txt
app/app.go       App e Ctx, senza comandi
todos/todos.go   importa app e contiene i comandi
main.go          importa app e todos e registra i comandi
```

Un pacchetto riutilizzabile non conosce la tua `App`: usa `gowuwu.Ctx` e `auth.MustUser(c)`.

## 12. Scrivere un canale

Anche un canale è un'estensione, e può fare tutto quello che fanno i canali ufficiali. Questo esegue un comando quando arriva un messaggio.

`topic/topic.go`:

```go
package topic

import (
	"context"

	"github.com/gowuwu/gowuwu"
)

type Broker interface {
	Subscribe(ctx context.Context, topic string, handle func(data []byte) error)
}

type Config struct{ Broker Broker }

type Topics[S any] struct{ gowuwu.Ext[S] }

func (t *Topics[S]) Topic(name string) *S { return t.SetCommand(topic(name)) }

type topic string

func (*Topics[S]) Extend(app *gowuwu.Group) {
	cfg, _ := app.Config[Config]()
	if cfg.Broker == nil {
		app.Fail("needs topic.Config{Broker: ...}")
		return
	}
	app.Each(func(cmd *gowuwu.Command) error {
		if name, ok := cmd.Find[topic](); ok {
			cmd.Expose("topic", string(name))
		}
		return nil
	})
	app.Start(func(ctx context.Context, cmds []*gowuwu.Command) error {
		for _, cmd := range cmds {
			if name, ok := cmd.Exposed("topic"); ok {
				cfg.Broker.Subscribe(ctx, name, func(data []byte) error {
					req := gowuwu.Request{Channel: "topic", Read: gowuwu.ReadJSON(data, cmd.Fields)}
					return cmd.Run(ctx, req, func(any) error { return nil })
				})
			}
		}
		<-ctx.Done()
		return nil
	})
}
```

Con `topic.Topics[App]` in `App` si scrive `app.Add(todos.Create).Topic("todos.new")`.

- `cmd.Expose` collega il comando al canale. Due comandi con lo stesso indirizzo bloccano l'avvio.
- `cmd.Run` applica regole, valori e validazione, come `Call`. Le regole girano prima di leggere l'input.
- Per la documentazione ci sono `cmd.Fields`, `cmd.Out`, `cmd.Errors` e `gowuwu.NewSchemas`.

## 13. Test

```go
ctx := auth.WithUser(t.Context(), auth.User{Name: "ada"})

// solo la funzione, senza regole né validazione
todo, err := gowuwu.Test(ctx, todos.Create, NewTodo{Title: "Milk"})

// tutto il comando, dopo app.Build
todo, err = app.Call(ctx, todos.Create, NewTodo{Title: "Milk"})

// HTTP, senza aprire porte
h, err := app.Handler()
```

Rinominare un metodo cambia il suo nome pubblico, se non usi `.Name`. Per accorgersene si confrontano in CI `app.Spec()` e i nomi di `app.Commands()` con una copia salvata.

## 14. Tutto insieme

`server.go`:

```go
package main

import (
	"log/slog"
	"time"

	"example.com/todoapp/auth"
	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/cli"
	"github.com/gowuwu/gowuwu/cron"
	"github.com/gowuwu/gowuwu/mcp"
	"github.com/gowuwu/gowuwu/web"
)

type App struct {
	gowuwu.App[App]
	web.Routes[App]
	cli.CommandLine[App]
	mcp.Tools[App]
	cron.Jobs[App]
	auth.Auth[App]
}

type Ctx[In any] = gowuwu.AppCtx[App, In]

func logCalls(g *gowuwu.Group) {
	g.Each(func(cmd *gowuwu.Command) error {
		cmd.Wrap(func(c *gowuwu.Call, next gowuwu.Next) error {
			start := time.Now()
			err := next(c)
			slog.Info(cmd.Name, "channel", c.Channel(), "took", time.Since(start), "err", err)
			return err
		})
		return nil
	})
}

func newApp(db *DB, todos *Todos) *App {
	app := gowuwu.NewApp[App](
		web.Config{Addr: ":8080"},
		auth.Config{FindUser: db.FindUser},
	)
	app.Use(logCalls)
	app.Add(todos.Cleanup).CLI().Cron("0 3 * * *")

	g := app.Group().Path("/todos")
	g.Add(todos.List).Get("").CLI().MCP(mcp.ReadOnly)
	g.Add(todos.Create).Post("").Status(201).SignedIn().CLI()
	g.Add(todos.Import).Post("/import").SignedIn().CLI()
	g.Add(todos.Export).Get("/export")

	one := g.Group().Path("/{id}").Errors(ErrNotFound)
	one.Add(todos.Get).Get("").CLI()
	one.Add(todos.Update).Put("").CLI().MCP()
	one.Add(todos.Delete).Delete("").CLI()

	app.Mount("POST /mcp", app.MCPHandler())
	return app
}

func main() {
	db := OpenDB()
	newApp(db, &Todos{db}).Run()
}
```

`todos.go`:

```go
package main

import (
	"context"
	"strings"

	"example.com/todoapp/auth"
	"github.com/gowuwu/gowuwu"
)

type Todo struct {
	ID    int
	Title string
	By    string
	Done  bool
}

type ListTodos struct{ Done *bool }

type TodoID struct {
	ID int `validate:"required"`
}

type EditTodo struct {
	ID    int    `validate:"required"`
	Title string `validate:"required,max=100"`
	Done  bool
}

type TitleList struct {
	Titles []string `validate:"required"`
}

type NewTodo struct {
	Title string `validate:"required,max=100"`
}

func (in *NewTodo) InTransform(ctx context.Context) error {
	in.Title = strings.TrimSpace(in.Title)
	return nil
}

var (
	ErrNotFound = gowuwu.NotFound("todo not found")
	ErrReserved = gowuwu.Invalid("this title is reserved")
)

type Todos struct{ db *DB }

func (t *Todos) List(c *Ctx[ListTodos]) ([]Todo, error) { return t.db.List(c, c.In.Done) }
func (t *Todos) Get(c *Ctx[TodoID]) (Todo, error)       { return t.db.Get(c, c.In.ID) }

func (t *Todos) Create(c *Ctx[NewTodo]) (Todo, error) {
	return t.add(c, c.In.Title, c.Ext().MustUser())
}

func (t *Todos) Import(c *Ctx[TitleList]) (int, error) {
	user := c.Ext().MustUser()
	for n, title := range c.In.Titles {
		if _, err := t.add(c, title, user); err != nil {
			return n, err
		}
	}
	return len(c.In.Titles), nil
}

// add è una normale funzione, usata da Create e Import.
func (t *Todos) add(ctx context.Context, title string, by auth.User) (Todo, error) {
	if title == "inbox" {
		return Todo{}, ErrReserved
	}
	return t.db.Insert(ctx, Todo{Title: title, By: by.Name})
}

func (t *Todos) Update(c *Ctx[EditTodo]) (Todo, error) {
	return t.db.Update(c, c.In.ID, c.In.Title, c.In.Done)
}

func (t *Todos) Delete(c *Ctx[TodoID]) (gowuwu.NoOutput, error) {
	return nil, t.db.Delete(c, c.In.ID)
}

func (t *Todos) Export(c *Ctx[gowuwu.NoInput]) (gowuwu.Stream[Todo], error) {
	return t.db.All(c)
}

func (t *Todos) Cleanup(c *Ctx[gowuwu.NoInput]) (gowuwu.NoOutput, error) {
	return nil, t.db.DeleteDone(c)
}
```

`DB` e `OpenDB` sono codice dell'app. Quando una todo non esiste, `DB` restituisce `ErrNotFound`.
