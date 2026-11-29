# gowuwu

## Questo file

Questo file descrive gowuwu come se esistesse già: solo come si usa, con il codice.
Ogni sezione aggiunge una cosa alla stessa app di todo. Il framework non è ancora scritto.

gowuwu collega i tuoi comandi Go a più canali: HTTP, CLI, MCP, cron e quelli che aggiungi tu.

- **Nel core:** comandi, HTTP, estensioni, validazione, errori e OpenAPI.
- **In pacchetti ufficiali a parte:** gli altri canali (`cli`, `mcp`, `cron`), `security` e `observability`. Sono estensioni come le tue e si accendono solo se le aggiungi.

Serve Go 1.27.

## 1. Il primo comando

```go
package main

import "github.com/gowuwu/gowuwu"

func hello(c *gowuwu.Ctx[gowuwu.NoInput]) (string, error) { return "hello", nil }

func main() {
	app := gowuwu.New()
	app.Get("/hello", hello)
	app.Run()
}
```

- Un comando ha sempre questa forma: `func(c *gowuwu.Ctx[Input]) (Output, error)`.
- `c` è anche un `context.Context`.
- `Run` ascolta su `$PORT` o su `:8080`. `app.Addr(":9000")` cambia l'indirizzo.
- Per le rotte ci sono `Get`, `Post`, `Put`, `Patch` e `Delete`.

Di solito un comando è un metodo, e le dipendenze sono i campi della struct. `DB` è codice dell'app.

```go
type Todos struct{ db *DB }

func (t *Todos) Cleanup(c *gowuwu.Ctx[gowuwu.NoInput]) (gowuwu.NoOutput, error) {
	return nil, t.db.DeleteDone(c)
}
```

Il nome viene dal metodo: `Todos.Cleanup` diventa `todos.cleanup`. Lo usano OpenAPI, CLI e MCP. `.Name("...")` lo cambia. Una funzione anonima deve avere `.Name`.

## 2. Input

L'input è una struct, già letta e validata in `c.In`. Non servono tag.

```go
type EditTodo struct {
	ID    int
	Title string
	Done  bool
}

func (t *Todos) Update(c *gowuwu.Ctx[EditTodo]) (Todo, error) {
	return t.db.Update(c, c.In.ID, c.In.Title, c.In.Done)
}

app.Put("/todos/{id}", todos.Update)
```

| Campo | Da dove arriva su HTTP |
| --- | --- |
| ha lo stesso nome di un `{parametro}` | path |
| gli altri, con GET e DELETE | query |
| gli altri, con POST, PUT e PATCH | body, JSON o form |

- Per cambiare la sorgente basta un tag: `path`, `query`, `header`, `cookie` o `body`. Per esempio ``Key string `header:"Idempotency-Key"` ``.
- Nel JSON `DueAt` diventa `dueAt`. Il tag `json` cambia il nome.
- Un puntatore distingue un campo che manca dal valore zero.
- Un campo sconosciuto nel body è un errore 400.
- Se un `{parametro}` non ha un campo, o ne ha due possibili, l'app non parte. Non parte nemmeno se lo stesso input prende l'ID dal path in una rotta e dal body o dalla query in un'altra.

## 3. Output

La forma del comando non cambia mai. Cambia solo il tipo di output.

| Output | Su HTTP |
| --- | --- |
| `Todo`, `[]Todo`, `string`… | 200 e JSON |
| `gowuwu.NoOutput`, con `return nil, err` | 204 |
| `gowuwu.Stream[Todo]` | una riga JSON per elemento, oppure SSE se il client lo chiede |

```go
func (t *Todos) Export(c *gowuwu.Ctx[gowuwu.NoInput]) (gowuwu.Stream[Todo], error) {
	return t.db.All(c)
}
```

- `gowuwu.Stream[T]` è `iter.Seq2[T, error]`. L'`error` del comando è quello che arriva prima dello stream. Quelli a metà arrivano dall'iteratore.
- Se il primo elemento è un errore, HTTP risponde con il suo status. Se l'errore arriva dopo, le righe JSON si interrompono con un errore di connessione e SSE manda un evento di errore.
- `.Status(201)` cambia lo status: `app.Post("/todos", todos.Create).Status(201)`.

## 4. Errori

Un errore si dichiara una volta. Sul canale HTTP esce come `application/problem+json` (RFC 9457).

```go
var ErrNotFound = gowuwu.NewError(404, "todo not found")

app.Get("/todos/{id}", todos.Get).Errors(ErrNotFound)
```

- Il comando lo restituisce come un normale `error`: `return Todo{}, ErrNotFound`.
- `.Errors(...)` lo aggiunge alla documentazione. Gli errori di input e delle estensioni si documentano da soli.
- Ogni altro errore, o un panic, diventa un 500 senza dettagli per chi chiama.

## 5. Validazione

I tag sono quelli di `go-playground/validator`. `InTransform` è facoltativo, gira prima dei tag e può sia cambiare l'input sia rifiutarlo.

```go
var ErrReserved = gowuwu.NewError(400, "this title is reserved")

type NewTodo struct {
	Title string `validate:"required,max=100"`
}

func (in *NewTodo) InTransform(ctx context.Context) error {
	in.Title = strings.TrimSpace(in.Title)
	if in.Title == "inbox" {
		return ErrReserved
	}
	return nil
}
```

Un input non valido dà 400, con l'elenco dei campi sbagliati. Le regole che OpenAPI sa descrivere finiscono anche nello schema.

## 6. Gruppi

Quello che metti su un gruppo vale per tutto quello che sta sotto, anche nei gruppi interni. Non vale mai per chi sta sopra o accanto.

```go
g := app.Group("/todos")
g.Get("", todos.List)
g.Post("", todos.Create).Status(201)

one := g.Group("/{id}").Errors(ErrNotFound)
one.Get("", todos.Get)
one.Delete("", todos.Delete)
```

## 7. OpenAPI

Il documento è su `/openapi.json` e viene dal codice: nomi, tag, input, output, status, regole ed errori.

- `.Doc("...")` aggiunge una descrizione a un comando. La usano anche CLI e MCP.
- Titolo e versione vengono dal modulo Go. `app.Info("Todo", "1.0.0")` li cambia.
- `app.OpenAPI("/api.json")` cambia il percorso. Con `""` il documento non viene servito.
- `app.Spec()` restituisce il documento senza avviare il server.

## 8. Altri canali e metodi nella catena

Dichiara un tipo `App` e aggiungi una riga per ogni pacchetto. Ogni riga attiva il pacchetto e aggiunge i suoi metodi alla catena. Al posto di `gowuwu.New()` usa `gowuwu.NewApp[App]()`.

```go
type App struct {
	gowuwu.App[App]
	cli.CommandLine[App] // ogni comando è anche nella CLI
	mcp.Tools[App]       // ogni GET è anche un tool MCP
	cron.Jobs[App]       // aggiunge .Cron
}

app := gowuwu.NewApp[App]()
app.Post("/cleanup", todos.Cleanup).Cron("0 3 * * *") // HTTP, CLI e cron
app.Put("/todos/{id}", todos.Update).MCP()            // HTTP, CLI e MCP
app.Command(todos.Cleanup).Name("clean")              // solo CLI
```

- **CLI:** il nome del comando diventa `todoapp todos update 1 --title Milk`. I parametri del path sono argomenti, gli altri sono flag. `.NoCLI()` nasconde un comando. Senza argomenti, il programma avvia l'app.
- **MCP:** l'endpoint è `/mcp`. `.MCP()` aggiunge comandi diversi da GET, `.NoMCP()` ne toglie. Gli stream non diventano tool.
- **Cron:** `.Cron` accetta uno o più orari. I comandi con input obbligatorio non si possono usare, e l'app non parte.
- `.MCP()` e `.NoCLI()` funzionano anche su un gruppo e valgono per tutto quello che sta sotto.
- Se togli `cron.Jobs[App]`, `.Cron` non compila più.
- Un comando senza nessun canale blocca l'avvio.
- `App` può contenere solo estensioni. Le dipendenze vanno nelle struct dei comandi.

## 9. Estensioni

Plugin e moduli sono la stessa cosa: una **estensione**, cioè una funzione che riceve un gruppo. Può aggiungere tutto quello che aggiungi tu: comandi, rotte, gruppi, altre estensioni, regole, valori per `c`, middleware, errori e codice da avviare con l'app.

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

app.Use(logCalls)                  // tutta l'app
app.Group("/todos").Use(logCalls)  // oppure solo questo gruppo
```

| Metodo | Cosa fa per tutto quello che sta sotto |
| --- | --- |
| `Wrap` | gira intorno a ogni comando, su ogni canale. Negli stream `next` torna dopo l'ultimo elemento |
| `Each` | vede ogni comando, con nome, path e input, e può cambiarlo. Prima girano quelli più esterni |
| `Provide` | aggiunge un valore a `c` |
| `Middleware` | aggiunge un middleware `net/http`, solo su HTTP |
| `Start` | gira con l'app e si ferma quando il suo context finisce |
| `Use`, `Group`, `Get`, `Command`, `Handle`… | aggiunge altro, come nell'app |

- L'ordine delle righe non conta per decidere quali comandi sono coperti: conta il gruppo. `Use` copre anche i comandi scritti prima.
- I `Wrap` si sommano sempre, da quello più esterno a quello più interno. Uno più vicino non sostituisce quelli sopra. Chi non chiama `next` ferma il comando.
- Dopo l'avvio l'app non si può più cambiare.

## 10. Valori tipizzati in `c`

Un'estensione può dare un valore a ogni chiamata. Il comando lo legge da `c`, e il client non può impostarlo.

```go
type Lang string

func readLang(c *gowuwu.Call) (Lang, error) {
	return Lang(cmp.Or(c.Meta("Accept-Language"), "en")), nil
}

// Ctx è il contesto dei comandi che usano questi valori.
type Ctx[In any] struct {
	gowuwu.Ctx[In]
	Lang Lang
}

func (t *Todos) Create(c *Ctx[NewTodo]) (Todo, error) {
	return t.db.Insert(c, c.In.Title, string(c.Lang))
}

app.Provide(readLang)
```

- Per aggiungere un altro valore basta un altro campo in `Ctx`. I comandi che non usano questi valori continuano a usare `gowuwu.Ctx`.
- `c.Meta` legge un header su HTTP e MCP, e `--meta Accept-Language=it` sulla CLI.
- Se manca chi fornisce il valore, o se lo forniscono in due, l'app non parte e indica la riga da correggere.
- Il valore si calcola solo se serve, al massimo una volta per chiamata e prima di leggere l'input. Per bloccare tutti i comandi di un gruppo si usa `Wrap`.
- `app.Provide(f, ErrX)` documenta l'errore solo nei comandi che usano il valore.

## 11. Un pacchetto che aggiunge un metodo

`timeout` è un pacchetto di esempio. Aggiungere `timeout.Timeouts[App]` ad `App` dà 30 secondi a ogni comando, e `.Timeout` cambia il limite.

`timeout/timeout.go`:

```go
package timeout

import (
	"context"
	"errors"
	"time"

	"github.com/gowuwu/gowuwu"
)

var ErrTimeout = gowuwu.NewError(504, "the command took too long")

type Timeouts[S any] struct{ gowuwu.Ext[S] }

// Timeout cambia il limite per tutto quello che sta sotto.
func (t *Timeouts[S]) Timeout(d time.Duration) *S { return t.Set(limit(d)) }

type limit time.Duration

// Extend è l'estensione: gira appena l'app viene creata.
func (*Timeouts[S]) Extend(app *gowuwu.Group) {
	app.Each(func(cmd *gowuwu.Command) error {
		d, ok := cmd.Find[limit]() // l'impostazione più vicina
		if !ok {
			d = limit(30 * time.Second)
		}
		cmd.Errors = append(cmd.Errors, ErrTimeout) // anche in OpenAPI
		cmd.Wrap(func(c *gowuwu.Call, next gowuwu.Next) error {
			ctx, cancel := context.WithTimeout(c, time.Duration(d))
			defer cancel()
			err := next(ctx)
			if errors.Is(err, context.DeadlineExceeded) {
				return ErrTimeout
			}
			return err
		})
		return nil
	})
}
```

Ora il metodo funziona ovunque nella catena:

```go
g := app.Group("/todos").Timeout(5 * time.Second)   // tutto il gruppo
g.Get("/export", todos.Export).Timeout(time.Minute) // solo questo comando
```

- Per le impostazioni vince quella più vicina. Scriverla due volte nello stesso punto blocca l'avvio.
- `t.SetCommand` è come `t.Set`, ma vale solo sui comandi. `.Cron` funziona così.
- Se due pacchetti aggiungono lo stesso metodo, usarlo non compila. Per scegliere si scrive quel metodo su `App`.
- Dentro un'estensione, `*gowuwu.Group` non ha i metodi aggiunti dai pacchetti. Una funzione dell'app che li usa riceve `*App`.

## 12. Un nuovo canale

Anche un canale è un'estensione. Questo esegue un comando quando arriva un messaggio. `subscribe` è il codice che parla con il broker.

`topic/topic.go`:

```go
package topic

import (
	"context"

	"github.com/gowuwu/gowuwu"
)

type Topics[S any] struct{ gowuwu.Ext[S] }

func (t *Topics[S]) Topic(name string) *S { return t.SetCommand(topic(name)) }

type topic string

func (*Topics[S]) Extend(app *gowuwu.Group) {
	app.Each(func(cmd *gowuwu.Command) error {
		if name, ok := cmd.Find[topic](); ok {
			cmd.Expose("topic", string(name))
		}
		return nil
	})
	app.Start(listen)
}

func listen(ctx context.Context, cmds []*gowuwu.Command) error {
	for _, cmd := range cmds {
		if name, ok := cmd.Exposed("topic"); ok {
			subscribe(ctx, name, func(data []byte) error {
				read, err := gowuwu.ReadJSON(data, cmd.Fields)
				if err != nil {
					return err
				}
				req := gowuwu.Request{Channel: "topic", Read: read}
				return cmd.Run(ctx, req, func(any) error { return nil })
			})
		}
	}
	<-ctx.Done()
	return nil
}
```

Con `topic.Topics[App]` in `App` si scrive `app.Post("/todos", todos.Create).Topic("todos.new")`. Validazione, regole e valori di `c` sono gli stessi di HTTP. Due comandi sullo stesso topic bloccano l'avvio.

## 13. net/http

- `app.Build()` controlla tutta l'app e restituisce un normale `http.Handler`, senza aprire porte. Si può montare in qualsiasi server compatibile con `net/http`.
- `g.Handle("GET /logo.png", handler)` aggiunge un handler normale sotto il path del gruppo. Valgono anche i `Wrap` del gruppo.
- `g.Middleware(m)` accetta un normale middleware `net/http`.

## 14. Test

Un comando si prova senza server:

```go
todo, err := todos.Create(&Ctx[NewTodo]{
	Ctx:  gowuwu.Ctx[NewTodo]{In: NewTodo{Title: "Milk"}},
	Lang: "it",
})
```

Questa chiamata diretta salta estensioni e validazione. Per provare l'app intera:

```go
h, err := newApp(db).Build() // qui escono tutti gli errori di avvio
srv := httptest.NewServer(h)
```

Rinominare un metodo cambia il suo nome pubblico. Per accorgersene basta confrontare in CI `app.Spec()` con una copia salvata, e fare lo stesso con i nomi di `app.Commands()` per i comandi senza HTTP.

## 15. Tutto insieme

`main.go`:

```go
package main

import (
	"cmp"
	"log/slog"
	"time"

	"example.com/todoapp/timeout"
	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/cli"
	"github.com/gowuwu/gowuwu/cron"
	"github.com/gowuwu/gowuwu/mcp"
)

type App struct {
	gowuwu.App[App]
	cli.CommandLine[App]
	mcp.Tools[App]
	cron.Jobs[App]
	timeout.Timeouts[App]
}

type Ctx[In any] struct {
	gowuwu.Ctx[In]
	Lang Lang
}

type Lang string

func readLang(c *gowuwu.Call) (Lang, error) {
	return Lang(cmp.Or(c.Meta("Accept-Language"), "en")), nil
}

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

func newApp(db *DB) *App {
	todos := &Todos{db: db}

	app := gowuwu.NewApp[App]()
	app.Use(logCalls).Provide(readLang)
	app.Command(todos.Cleanup).Cron("0 3 * * *")

	g := app.Group("/todos").Timeout(5 * time.Second)
	g.Get("", todos.List)
	g.Post("", todos.Create).Status(201)
	g.Get("/export", todos.Export).Timeout(time.Minute)

	one := g.Group("/{id}").Errors(ErrNotFound)
	one.Get("", todos.Get)
	one.Put("", todos.Update).MCP()
	one.Delete("", todos.Delete)
	return app
}

func main() { newApp(OpenDB()).Run() }
```

`todos.go`:

```go
package main

import (
	"context"
	"strings"

	"github.com/gowuwu/gowuwu"
)

type Todo struct {
	ID    int
	Title string
	Lang  string
	Done  bool
}

type ListTodos struct{ Done *bool }

type TodoID struct{ ID int }

type EditTodo struct {
	ID    int
	Title string `validate:"required,max=100"`
	Done  bool
}

type NewTodo struct {
	Title string `validate:"required,max=100"`
}

func (in *NewTodo) InTransform(ctx context.Context) error {
	in.Title = strings.TrimSpace(in.Title)
	if in.Title == "inbox" {
		return ErrReserved
	}
	return nil
}

var (
	ErrNotFound = gowuwu.NewError(404, "todo not found")
	ErrReserved = gowuwu.NewError(400, "this title is reserved")
)

type Todos struct{ db *DB }

func (t *Todos) List(c *gowuwu.Ctx[ListTodos]) ([]Todo, error) {
	return t.db.List(c, c.In.Done)
}

func (t *Todos) Get(c *gowuwu.Ctx[TodoID]) (Todo, error) {
	return t.db.Get(c, c.In.ID)
}

func (t *Todos) Create(c *Ctx[NewTodo]) (Todo, error) {
	return t.db.Insert(c, c.In.Title, string(c.Lang))
}

func (t *Todos) Update(c *gowuwu.Ctx[EditTodo]) (Todo, error) {
	return t.db.Update(c, c.In.ID, c.In.Title, c.In.Done)
}

func (t *Todos) Delete(c *gowuwu.Ctx[TodoID]) (gowuwu.NoOutput, error) {
	return nil, t.db.Delete(c, c.In.ID)
}

func (t *Todos) Export(c *gowuwu.Ctx[gowuwu.NoInput]) (gowuwu.Stream[Todo], error) {
	return t.db.All(c)
}

func (t *Todos) Cleanup(c *gowuwu.Ctx[gowuwu.NoInput]) (gowuwu.NoOutput, error) {
	return nil, t.db.DeleteDone(c)
}
```

`DB` e `OpenDB` sono codice dell'app. Quando una todo non esiste, `DB` restituisce `ErrNotFound`.
