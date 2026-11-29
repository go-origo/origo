# gowuwu

## Questo file

Questo file descrive gowuwu come se esistesse già: solo come si usa, con il codice.
Ogni sezione aggiunge una cosa alla stessa app di todo. Il framework non è ancora scritto.

Riparte da `IDEADX-improved.md` e ci aggiunge quello che abbiamo deciso dopo: output tipato, errori dichiarati sui tipi, un metodo per canale per i casi difficili e il lifecycle delle estensioni. Quello che queste idee sostituiscono non c'è più, per esempio `.Status(201)` e `.Errors(...)` sulle rotte.

gowuwu esegue i tuoi comandi Go e li collega ai canali che scegli: HTTP, CLI, MCP, cron e quelli della community.

- **Nel core:** comandi, estensioni, validazione, errori e schemi. Il core non conosce nessun canale, nemmeno HTTP.
- **In pacchetti ufficiali a parte:** i canali `web` (HTTP e OpenAPI), `cli`, `mcp` e `cron`, più `security` e `observability`. Sono estensioni come le tue e usano la stessa API pubblica.

Serve Go 1.27, per i metodi generici.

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
created, err := app.Call(ctx, todos.Create, NewTodo{Title: "Milk"})
_, err = app.Call(ctx, todos.Cleanup, nil) // senza input e senza output
```

- `Call` applica validazione, regole e valori delle estensioni, anche se il comando non ha canali.
- Input e output sono tipizzati: se sbagli, non compila. `Call` restituisce l'output intero, quindi con un output come `Created` (sezione 8) la todo è in `created.Body`.
- Si usa dopo `Build`. `app.Run()` e `app.Handler()` lo chiamano da soli. Prima di `Build` restituisce un errore.
- Il metodo chiamato deve appartenere alla stessa istanza passata ad `Add`.
- Usa un metodo con receiver puntatore, come `func (t *Todos)`. Una funzione anonima, un metodo con receiver valore o un metodo preso da un'interfaccia vanno tenuti in una variabile, da passare sia ad `Add` sia a `Call`.
- Se il metodo è registrato più volte con istanze diverse, `Call` riconosce quella giusta. Se la stessa istanza è in più gruppi, chiamalo dal gruppo: `admin.Call(...)`. Se la scelta è ambigua, `Call` restituisce un errore.

Un comando non può chiamare un altro comando: `Call` con il suo context restituisce un errore. Il codice in comune va in una normale funzione:

```go
func (t *Todos) Create(c *gowuwu.Ctx[NewTodo]) (Created, error) {
	todo, err := t.add(c, c.In.Title)
	return created(todo), err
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
type TodoID struct {
	ID int `validate:"required"`
}

type EditTodo struct {
	TodoID
	Title string `validate:"required,max=100"`
	Done  bool
}

func (t *Todos) Update(c *gowuwu.Ctx[EditTodo]) (Todo, error) {
	return t.db.Update(c, c.In.ID, c.In.Title, c.In.Done)
}
```

- Nel JSON `DueAt` diventa `dueAt`. Il tag `json` cambia il nome, e lo stesso nome vale per i flag della CLI e gli argomenti di MCP.
- Un puntatore distingue un campo che manca dal valore zero.
- Un campo sconosciuto nel JSON è un errore.
- Un tipo con `MarshalText` e `UnmarshalText` ha la stessa forma su tutti i canali: un importo come `"25.50"` è testo nel JSON, in un flag e in un argomento MCP.

La forma del comando non cambia mai. Cambia solo il tipo di output:

| Output | Significato |
| --- | --- |
| `Todo`, `[]Todo`, `string`… | un risultato |
| una struct con un campo `Body` | un risultato in `Body`, e negli altri campi i dettagli della risposta, come status e header (sezione 8) |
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

Quello che è vero del comando, chiunque lo monti, sta nei suoi tipi: errori, status, header, cookie. La registrazione contiene solo le scelte di chi monta (sezione 7). Per i casi che i tag non coprono, input e output hanno un metodo per canale (sezioni 8 e 9). È lo stesso schema della validazione: i tag per i casi comuni, un metodo per quelli difficili.

## 4. Errori e validazione

Un errore si dichiara una volta e vale per ogni canale.

```go
var ErrNotFound = gowuwu.NotFound("todo not found")
```

- Ci sono `Invalid`, `Unauthenticated`, `Forbidden`, `NotFound`, `Conflict`, `Limited`, `Unavailable` e `Timeout`.
- Il comando lo restituisce come un normale `error`: `return Todo{}, ErrNotFound`.
- I canali nascondono i dettagli di ogni altro errore o panic. `app.Call` invece restituisce l'errore originale.

**Gli errori si documentano sul tipo a cui appartengono.** Il 404 appartiene all'ID di una todo, quindi lo dichiara `TodoID`:

```go
func (TodoID) Errors() []error { return []error{ErrNotFound} }
```

Ogni comando che ha un `TodoID` nell'input mostra il 404 in OpenAPI e nella descrizione per CLI e MCP. Vale anche per `EditTodo`, che lo contiene per embedding. Un comando nuovo con input `TodoID` lo eredita senza scrivere niente.

- Il framework guarda l'input, i suoi campi e i loro tipi, ricorsivamente. Guarda anche i valori che il comando riceve dalle estensioni.
- **L'output non si guarda.** Un comando che restituisce una `Todo` non dà "todo non trovata" solo perché la `Todo` contiene un ID.
- Gli errori delle estensioni, come quello di `.SignedIn()`, si documentano da soli. `web` aggiunge quelli dell'input.
- Per un tipo che non è tuo si usa una registrazione, una volta sola: `var _ = gowuwu.Errors[uuid.UUID](ErrBadID)`.
- Un'op può mostrare un errore che non restituisce mai. Un errore che non appartiene a nessun tipo, come un timeout del DB, resta un 500 generico.

Un errore con dei dati è una struct che restituisce un errore del framework da `Unwrap`. I campi vanno nella risposta, e il tipo di errore viene da quello che `Unwrap` restituisce:

```go
var ErrTooMany = gowuwu.Limited("too many todos")

type TooMany struct {
	Max int
}

func (TooMany) Error() string { return ErrTooMany.Error() }
func (TooMany) Unwrap() error { return ErrTooMany }

func (NewTodo) Errors() []error { return []error{ErrReserved, TooMany{}} }
```

`errors.Is(err, ErrTooMany)` funziona, e su HTTP la risposta 429 ha anche `"max": 500`, con lo schema in OpenAPI.

I tag di validazione sono quelli di `go-playground/validator`. `InTransform` è facoltativo, gira prima dei tag e può sia cambiare l'input sia rifiutarlo. Dopo i tag gira `Validate`, anche lui facoltativo, per le regole che legano più campi.

```go
type NewTodo struct {
	Title string `validate:"required,max=100"`
}

func (in *NewTodo) InTransform(ctx context.Context) error {
	in.Title = strings.TrimSpace(in.Title)
	return nil
}
```

Se l'input non è valido, l'errore elenca i campi sbagliati. Un tag di validazione che non si sa tradurre in JSON Schema blocca l'avvio.

## 5. Estensioni e canali

Dichiara un tipo `App` e aggiungi una riga per ogni pacchetto. Ogni riga attiva il pacchetto e aggiunge i suoi metodi alla catena. Al posto di `gowuwu.New()` usa `gowuwu.NewApp[App]()`.

```go
type App struct {
	gowuwu.App[App]
	web.Routes[App]      // .Get, .Post, .Path…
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
g.Add(todos.Create).Post("")

one := g.Group().Path("/{id}")
one.Add(todos.Get).Get("")
one.Add(todos.Delete).Delete("").Confirm("Delete todo {id}?")
```

- Un gruppo del core è solo un insieme di comandi. I prefissi dei path vengono da `web`.
- L'ordine delle righe non decide quali comandi sono coperti: conta il gruppo.

Nella catena si scrivono solo le scelte di chi monta il comando, cioè quello che due app diverse potrebbero decidere in modo diverso: path, canali, regole come `.SignedIn()`, `.Timeout`, `.Confirm`, `.Doc` e `.Name`. Status, header, cookie ed errori non si scrivono qui. Sono fatti del comando e stanno nei suoi tipi.

`.Confirm("...")` chiede una conferma prima di eseguire il comando. Sulla CLI è un prompt `[y/N]`, saltato con `--yes`. Su MCP diventa una richiesta di conferma al client. Su HTTP non fa niente, perché il client ha già deciso. I `{segnaposto}` usano i nomi dei campi come stanno sul filo, e il valore passa da `String()` quando c'è.

## 8. HTTP

I metodi del pacchetto `web` sono `Get`, `Post`, `Put`, `Patch` e `Delete`.

| Campo dell'input | Da dove arriva |
| --- | --- |
| ha lo stesso nome di un `{parametro}` | path |
| gli altri, con GET e DELETE | query |
| gli altri, con POST, PUT e PATCH | body, JSON o form |

- Per cambiare la sorgente basta un tag: `path`, `query`, `header`, `cookie` o `body`. Per esempio ``Key string `header:"Idempotency-Key"` ``.
- Sulla CLI e su MCP un campo `header` diventa un flag e un argomento con il nome dell'header in minuscolo: `--idempotency-key`.
- `Authorization` e `Cookie` interi non si leggono con un tag `header`: appartengono alle estensioni, e l'app non parte. Un singolo cookie si legge con il tag `cookie`.
- Se un `{parametro}` non ha un campo, o ne ha due possibili, l'app non parte. Non parte nemmeno se lo stesso input prende l'ID dal path in una rotta e dalla query o dal body in un'altra.

### La risposta

Lo status è 200, oppure 204 con `NoOutput`. Quando serve altro, l'output è una struct che descrive la risposta:

```go
type Created struct {
	Status   int    `status:"201"`
	Location string `header:"Location"`
	Body     Todo
}

func created(todo Todo) Created {
	return Created{Location: fmt.Sprintf("/todos/%d", todo.ID), Body: todo}
}
```

| Campo dell'output | Cosa diventa |
| --- | --- |
| `Body` | il corpo della risposta, con il suo schema |
| `Status int` con il tag `status:"..."` | lo status. Il tag elenca tutti quelli possibili |
| un campo con il tag `header:"..."` | un header della risposta. `default:"..."` dà il valore se il campo è vuoto |
| `http.Cookie` (o `[]http.Cookie`) con `header:"Set-Cookie"` | un cookie. `MaxAge: -1` lo cancella. Un cookie senza nome non parte |
| `Body []byte` con un header `Content-Type` | un corpo grezzo, come un CSV o un PDF |

- Se `Status` vale zero, lo status è il primo del tag. `Created` non lo imposta mai.
- Uno status che il tag non elenca blocca la risposta: panic in sviluppo, 500 in produzione. Così OpenAPI non mente.
- Uno status che dipende dal risultato si sceglie nel comando:

```go
type Saved struct {
	Status int `status:"200,201"`
	Body   Todo
}

func (t *Todos) Put(c *gowuwu.Ctx[EditTodo]) (Saved, error) {
	todo, isNew, err := t.db.Upsert(c, c.In.ID, c.In.Title, c.In.Done)
	if isNew {
		return Saved{Status: 201, Body: todo}, err
	}
	return Saved{Body: todo}, err
}
```

- Se il comando restituisce un errore, nessun campo dell'output parte, cookie compresi.

### Errori

Gli errori escono come `application/problem+json` (RFC 9457). `gowuwu.NotFound` diventa 404. Per uno status diverso si usa `gowuwu.Conflict("no credit left").With(web.Status(402))`, ed è l'unico modo: un errore-struct prende lo status da quello che restituisce `Unwrap`.

### Stream

Uno stream manda una riga JSON per elemento, oppure SSE se il client lo chiede. Se il primo elemento è un errore, la risposta ha il suo status. Se l'errore arriva dopo, le righe JSON si interrompono con un errore di connessione e SSE manda un evento di errore.

### Casi difficili: il metodo `HTTP`

Quando i tag non bastano, l'output può avere un metodo `HTTP(*web.Response) error` e l'input un metodo `HTTP(*web.Request) error`. Ricevono una struct con quello che serve su HTTP, come `RawBody`, `Header`, `SetCookie` e un `io.Writer`.

```go
type TodoCSV struct {
	ContentType string `header:"Content-Type" default:"text/csv"`
	Todos       []Todo
}

func (o TodoCSV) HTTP(r *web.Response) error {
	w := csv.NewWriter(r)
	for _, t := range o.Todos {
		w.Write([]string{strconv.Itoa(t.ID), t.Title, strconv.FormatBool(t.Done)})
	}
	w.Flush()
	return w.Error()
}

var ErrBadSignature = gowuwu.Unauthenticated("bad signature")

type Hook struct {
	Signature string `header:"X-Signature"`
	Titles    []string
}

func (Hook) Errors() []error { return []error{ErrBadSignature} }

func (in *Hook) HTTP(r *web.Request) error {
	body, err := r.RawBody()
	if err != nil {
		return err
	}
	if !validSignature(body, in.Signature) {
		return ErrBadSignature
	}
	return nil
}
```

Tre regole tengono vero OpenAPI:

1. **I tag dichiarano, il metodo riempie.** Il metodo può usare solo gli status e gli header dichiarati nei tag. Per questo `Content-Type` e `X-Signature` sono campi.
2. **Il metodo aggiunge, non sostituisce.** Prima il framework applica i tag, poi chiama `HTTP`. Se il metodo non scrive il corpo, lo scrive il framework. Gli errori non passano mai dal metodo, e un errore restituito dal metodo è un 500.
3. **L'ordine dell'input è fisso:** binding e tag, poi `HTTP`, poi `InTransform`, i tag `validate` e `Validate`. Il metodo prepara i dati, la validazione resta una sola per tutti i canali.

### OpenAPI

**OpenAPI** è su `/openapi.json` e viene dal codice: nomi, input, output, status, header, cookie, regole ed errori. Gli status e gli header vengono dai tipi di output, gli errori dai tipi di input e dalle estensioni.

- `.Doc("...")` aggiunge una descrizione, usata anche dagli altri canali.
- `web.Config{Title: "Todo", Version: "1.0.0"}` imposta titolo e versione. `OpenAPI` cambia il percorso e `NoOpenAPI: true` lo spegne.
- `app.Spec()` restituisce il documento senza aprire porte.

### net/http

- `app.Handler()` restituisce un normale `http.Handler`, senza aprire porte.
- `app.Handle("POST /form", handler)` aggiunge un tuo handler, protetto dalle regole che ha sopra. Può usare `app.Call(r.Context(), ...)`, e il comando usa lo stesso utente della richiesta. Con `gowuwu.Stop(r.Context(), err)` risponde con lo stesso errore che darebbe il comando.
- `app.Mount("POST /mcp", handler)` aggiunge l'endpoint di un altro canale. Le regole girano una sola volta, su ogni comando che l'endpoint esegue.
- `g.Middleware(m)` aggiunge un normale middleware `net/http`.

## 9. CLI, MCP e cron

```go
app.Add(todos.Update).Put("/todos/{id}").CLI().MCP()
app.Add(todos.List).Get("/todos").MCP(mcp.ReadOnly)
app.Add(todos.Delete).Delete("/todos/{id}").Confirm("Delete todo {id}?").CLI().MCP(mcp.Destructive)
app.Add(todos.Cleanup).Cron("0 3 * * *")

app.Mount("POST /mcp", app.MCPHandler()) // MCP anche su HTTP
```

**CLI:** `todoapp todos update --id 1 --title Milk`, oppure `todoapp todos update 1 Milk`. I dati come gli header si passano prima del comando: `--meta Authorization=ada`.

- Stampa solo `Body`: una tabella o chiave e valore se il terminale è interattivo, JSON con `--json`.
- Lo status non si vede. Un successo esce con 0, un errore va su stderr ed esce con un codice diverso da 0.
- Gli header della risposta si vedono solo con `--headers`.
- I cookie vanno in un file della CLI, `~/.config/todoapp/cookies.json` con permessi 0600, e i comandi dopo li rimandano. `MaxAge: -1` li cancella. Un cookie `HttpOnly` non viene mai stampato. `--cookie name=value` lo sostituisce per uno script.

**MCP:** `todoapp mcp` usa stdio. Per HTTP si monta `app.MCPHandler()`. Uno stream non può diventare un tool. `mcp.ReadOnly` e `mcp.Destructive` diventano gli hint del tool.

- Il risultato è `Body`, sia come `structuredContent` sia come testo.
- I cookie restano sul server, uno per ogni sessione MCP, e il modello non li vede mai. Se il server MCP è stateless non c'è dove tenerli: un comando che crea o legge cookie blocca l'avvio.

**Cron:** accetta uno o più orari. Un comando con input obbligatorio blocca l'avvio.

**Casi difficili.** Come per HTTP, input e output possono avere un metodo per canale: `CLI(*cli.Args) error` sull'input, `CLI(*cli.Output) error` e `MCP(*mcp.Result) error` sull'output. Le tre regole della sezione 8 valgono uguali.

```go
func (in *TitleList) CLI(a *cli.Args) error {
	if len(in.Titles) > 0 || !a.Piped() {
		return nil
	}
	return a.Lines(&in.Titles)
}

func (o TodoCSV) CLI(out *cli.Output) error { return out.Table(o.Todos) }
```

Così `cat list.txt | todoapp todos import` legge i titoli da stdin, e l'export in CSV sulla CLI esce come tabella.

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
| `Init` | apre una risorsa e restituisce la funzione che la chiude. Gira sempre, anche per un comando della CLI |
| `Start` | gira con l'app, solo quando serve i canali, e si ferma quando il suo context finisce |
| `Add`, `Group`, `Use`… | aggiungono altro, come nell'app |

- Le regole `Wrap` si sommano sempre. Una più interna non sostituisce quelle sopra. Chi non chiama `next` ferma il comando.
- Dentro un'estensione, `*gowuwu.Group` non ha i metodi aggiunti dai pacchetti. Una funzione dell'app che li usa riceve `*App`.

### Lifecycle

| Fase | Quando | Cosa gira | Se fallisce |
| --- | --- | --- | --- |
| 1. Dichiarazione | `NewApp`, `Use`, `Extend` | le estensioni aggiungono comandi, gruppi e impostazioni | |
| 2. Build | `Build()` o `Run()` | gli `Each`, dall'esterno all'interno. Poi i comandi sono definitivi, e un `Each` che ne aggiunge è un errore | tutti gli errori insieme, nessuna porta aperta |
| 3. Init | sempre | gli `Init`, nell'ordine dei `Use` | si chiudono al contrario quelli già aperti, e si esce |
| 4. Serve | solo con `todoapp` senza argomenti | si aprono i canali, poi partono gli `Start` | se uno si ferma con un errore si spegne tutto |
| 5. Shutdown | SIGTERM, oppure la fine del comando della CLI | i quattro passi sotto | |

Lo shutdown va in quest'ordine:

1. I canali smettono di prendere lavoro: HTTP non accetta connessioni, il cron non pianifica, un topic si disiscrive.
2. Si aspettano le chiamate in corso, fino a `app.ShutdownTimeout(30 * time.Second)`.
3. Si cancellano i context degli `Start`.
4. Le chiusure degli `Init` girano al contrario, quindi DB e tracer si chiudono per ultimi.

```go
func observability(g *gowuwu.Group) {
	var tp *trace.TracerProvider
	g.Init(func(ctx context.Context) (stop func(context.Context) error, err error) {
		tp, err = newTracerProvider(ctx)
		return tp.Shutdown, err
	})
	g.Each(func(cmd *gowuwu.Command) error {
		cmd.Wrap(func(c *gowuwu.Call, next gowuwu.Next) error {
			ctx, span := tp.Tracer("gowuwu").Start(c, cmd.Name)
			defer span.End()
			return next(c.With(ctx))
		})
		return nil
	})
}
```

- L'app è pronta quando tutti gli `Init` sono finiti e tutti i canali sono in ascolto.
- Nei test `Build()` si ferma alla fase 2. Per le fasi 3 e 5 ci sono `app.Init(ctx)` e `app.Shutdown(ctx)`.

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

func (t *Todos) Create(c *Ctx[NewTodo]) (Created, error) {
	todo, err := t.add(c, c.In.Title, c.Ext().MustUser())
	return created(todo), err
}
```

- `User()` restituisce anche l'errore. `MustUser()` ferma il comando con quell'errore, e le regole intorno lo ricevono come un normale `error`.
- `c.Ext()` contiene solo i metodi delle estensioni in `App`. Se togli `auth.Auth[App]`, `c.Ext().MustUser()` non compila.
- Se il comando usa delle goroutine, leggi l'utente prima di avviarle.
- `a.Set` salva un'impostazione, e vince quella più vicina. `a.SetCommand` vale solo su un comando. Scriverla due volte nello stesso punto blocca l'avvio.
- Se due pacchetti aggiungono lo stesso metodo, usarlo non compila. Per scegliere si scrive quel metodo su `App`.

Un valore può avere bisogno di essere chiuso alla fine della chiamata, come una transazione. `gowuwu.NewResource` restituisce anche la chiusura, che riceve l'errore del comando:

```go
var tx = gowuwu.NewResource(func(c *gowuwu.Call) (Tx, gowuwu.Release, error) {
	t, err := db.Begin(c)
	return t, func(cmdErr error) error {
		if cmdErr != nil {
			return t.Rollback()
		}
		return t.Commit()
	}, err
})
```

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

type Message struct {
	Topic string
	Data  []byte
}

type Reader interface{ Topic(m *Message) error }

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
					read := gowuwu.ReadJSON(data, cmd.Fields)
					req := gowuwu.Request{Channel: "topic", Read: read, Hook: func(in any) error {
						if r, ok := in.(Reader); ok {
							return r.Topic(&Message{Topic: name, Data: data})
						}
						return nil
					}}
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
- Un canale definisce la sua interfaccia per i casi difficili, come `Reader` qui sopra, e la cerca con una type assertion. `Hook` la chiama nello stesso punto in cui `web` chiama `HTTP`: dopo il binding e prima di `InTransform`. I canali ufficiali non hanno niente in più.
- Per la documentazione ci sono `cmd.Fields`, `cmd.Out`, `cmd.Errors` e `gowuwu.NewSchemas`.

## 13. Test

```go
ctx := auth.WithUser(t.Context(), auth.User{Name: "ada"})

// solo la funzione, senza regole né validazione
created, err := gowuwu.Test(ctx, todos.Create, NewTodo{Title: "Milk"})
// created.Body è la todo, created.Location il suo indirizzo

// tutto il comando, dopo app.Build
created, err = app.Call(ctx, todos.Create, NewTodo{Title: "Milk"})

// HTTP, senza aprire porte
h, err := app.Handler()

// un metodo HTTP da solo
r := webtest.NewResponse()
err = TodoCSV{Todos: list}.HTTP(r)
```

- Rinominare un metodo cambia il suo nome pubblico, se non usi `.Name`. Per accorgersene si confrontano in CI `app.Spec()` e i nomi di `app.Commands()` con una copia salvata.
- `webtest.Check(h, app.Spec())` manda le richieste di prova e controlla che ogni status, header e corpo ricevuto sia descritto in OpenAPI.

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
		web.Config{Addr: ":8080", Title: "Todo", Version: "1.0.0"},
		auth.Config{FindUser: db.FindUser},
	)
	app.Use(logCalls)
	app.Add(todos.Cleanup).CLI().Cron("0 3 * * *")

	g := app.Group().Path("/todos")
	g.Add(todos.List).Get("").CLI().MCP(mcp.ReadOnly)
	g.Add(todos.Create).Post("").SignedIn().CLI().MCP()
	g.Add(todos.Import).Post("/import").SignedIn().CLI()
	g.Add(todos.Export).Get("/export")
	g.Add(todos.ExportCSV).Get("/export.csv").CLI()

	one := g.Group().Path("/{id}")
	one.Add(todos.Get).Get("").CLI().MCP(mcp.ReadOnly)
	one.Add(todos.Update).Put("").CLI().MCP()
	one.Add(todos.Delete).Delete("").Confirm("Delete todo {id}?").CLI().MCP(mcp.Destructive)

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
	"encoding/csv"
	"fmt"
	"strconv"
	"strings"

	"example.com/todoapp/auth"
	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/cli"
	"github.com/gowuwu/gowuwu/web"
)

type Todo struct {
	ID    int
	Title string
	By    string
	Done  bool
}

var (
	ErrNotFound = gowuwu.NotFound("todo not found")
	ErrReserved = gowuwu.Invalid("this title is reserved")
	ErrTooMany  = gowuwu.Limited("too many todos")
)

type TooMany struct {
	Max int
}

func (TooMany) Error() string { return ErrTooMany.Error() }
func (TooMany) Unwrap() error { return ErrTooMany }

type ListTodos struct{ Done *bool }

type TodoID struct {
	ID int `validate:"required"`
}

func (TodoID) Errors() []error { return []error{ErrNotFound} }

type EditTodo struct {
	TodoID
	Title string `validate:"required,max=100"`
	Done  bool
}

type TitleList struct {
	Titles []string `validate:"required"`
}

func (TitleList) Errors() []error { return []error{ErrReserved, TooMany{}} }

func (in *TitleList) CLI(a *cli.Args) error {
	if len(in.Titles) > 0 || !a.Piped() {
		return nil
	}
	return a.Lines(&in.Titles)
}

type NewTodo struct {
	Title string `validate:"required,max=100"`
}

func (NewTodo) Errors() []error { return []error{ErrReserved, TooMany{}} }

func (in *NewTodo) InTransform(ctx context.Context) error {
	in.Title = strings.TrimSpace(in.Title)
	return nil
}

type Created struct {
	Status   int    `status:"201"`
	Location string `header:"Location"`
	Body     Todo
}

func created(todo Todo) Created {
	return Created{Location: fmt.Sprintf("/todos/%d", todo.ID), Body: todo}
}

type TodoCSV struct {
	ContentType string `header:"Content-Type" default:"text/csv"`
	Todos       []Todo
}

func (o TodoCSV) HTTP(r *web.Response) error {
	w := csv.NewWriter(r)
	for _, t := range o.Todos {
		w.Write([]string{strconv.Itoa(t.ID), t.Title, strconv.FormatBool(t.Done)})
	}
	w.Flush()
	return w.Error()
}

func (o TodoCSV) CLI(out *cli.Output) error { return out.Table(o.Todos) }

const maxTodos = 500

type Todos struct{ db *DB }

func (t *Todos) List(c *Ctx[ListTodos]) ([]Todo, error) { return t.db.List(c, c.In.Done) }
func (t *Todos) Get(c *Ctx[TodoID]) (Todo, error)       { return t.db.Get(c, c.In.ID) }

func (t *Todos) Create(c *Ctx[NewTodo]) (Created, error) {
	todo, err := t.add(c, c.In.Title, c.Ext().MustUser())
	return created(todo), err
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
	if n, err := t.db.Count(ctx); err != nil {
		return Todo{}, err
	} else if n >= maxTodos {
		return Todo{}, TooMany{Max: maxTodos}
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

func (t *Todos) ExportCSV(c *Ctx[gowuwu.NoInput]) (TodoCSV, error) {
	list, err := t.db.List(c, nil)
	return TodoCSV{Todos: list}, err
}

func (t *Todos) Cleanup(c *Ctx[gowuwu.NoInput]) (gowuwu.NoOutput, error) {
	return nil, t.db.DeleteDone(c)
}
```

`DB` e `OpenDB` sono codice dell'app. Quando una todo non esiste, `DB` restituisce `ErrNotFound`.

In `server.go` non c'è nessuno status e nessun errore. Il 201 di `todos.create` viene da `Created`, il 404 di `todos.get`, `todos.update` e `todos.delete` viene da `TodoID`, il 401 da `.SignedIn()`, il 400 e il 429 di `todos.create` e `todos.import` da `NewTodo` e `TitleList`.
