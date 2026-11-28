# gowuwu

## Questo file

- Descrive gowuwu come se esistesse già. Dice solo come si usa, al presente.
- Non ci sono ragionamenti, alternative o domande aperte: quelli si discutono altrove.
- Quando decidiamo qualcosa, questo file si aggiorna.
- Il codice è quello che si scriverà davvero, ma il framework non c'è ancora, quindi non gira.
- Contiene: installazione, canali e la loro config (con la conferma), nomi e gruppi, input, output ed errori, validazione, plugin, moduli, auth, authorization, moduli pronti, piano, back-office, test e un esempio completo in tre file.

---

## Installazione

```txt
go get github.com/gowuwu/gowuwu
```

I pacchetti sono `app`, `channel`, `problem`, `opt`, `authz`, `observability`, `security`, `i18n`, `openapi`, `apptest` e `authztest`. Si importano così: `github.com/gowuwu/gowuwu/app`.

---

## Il server più piccolo

Un comando, su HTTP.

```go
package main

import (
	"log"
	"net/http"

	"github.com/gowuwu/gowuwu/app"
	"github.com/gowuwu/gowuwu/problem"
)

type Todo struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

// GetTodo è l'input del comando: ID arriva dal path.
type GetTodo struct {
	ID string `path:"id"`
}

var ErrNotFound = problem.New(http.StatusNotFound, "TODO_NOT_FOUND", "Todo not found")

type Todos struct {
	items map[string]Todo
}

func (t *Todos) Get(c *app.Ctx[GetTodo]) (Todo, error) {
	todo, ok := t.items[c.Input.ID]
	if !ok {
		return Todo{}, ErrNotFound.Detail("no todo with id %q", c.Input.ID)
	}
	return todo, nil
}

func main() {
	todos := &Todos{items: map[string]Todo{"1": {ID: "1", Title: "Buy milk"}}}

	s := app.New(app.WithTitle("Todo API"), app.WithHTTP(":8080"))
	g := s.Group("todos") // path /todos, nomi todos.*
	g.Handle("get", todos.Get).
		Doc(app.Doc{Summary: "Get a todo", Errors: []error{ErrNotFound}}).
		Get("/{id}")

	if err := s.Run(); err != nil {
		log.Fatal(err)
	}
}
```

- `s.Run()` controlla tutto all'avvio: tag, rotte, nomi e plugin. Se qualcosa non va, stampa tutti gli errori insieme e non parte.
- Su SIGTERM finisce le richieste in corso, ferma i moduli ed esce.
- `{id}` nel path vuole un campo `path:"id"` nell'input, altrimenti è un errore all'avvio.
- Hai l'op su HTTP, `GET /todos/{id}`, e niente altro: nessuna OpenAPI. Per averla aggiungi il modulo: `s.Modules(openapi.New(openapi.Config{UI: "/docs"}))` (vedi «openapi»).

---

## Canali

I canali sono quattro: HTTP, CLI, MCP e cron. Nessuno è acceso di default: accendi quelli che usi in `app.New`.

| Opzione | A cosa serve |
| --- | --- |
| `app.WithTitle`, `app.WithVersion` | titolo e versione, in `todoapp version` e, con il modulo `openapi`, nella spec |
| `app.WithHTTP(":8080")` | il canale HTTP, su questo indirizzo |
| `app.WithCLI(cfg ...channel.CLIConfig)` | il canale CLI; la config è facoltativa |
| `app.WithMCP(cfg ...channel.MCPConfig)` | il canale MCP; la config è facoltativa |
| `app.WithCron()` | il canale cron |
| `app.WithProblemBase(url)` | la base del campo `type` degli errori |
| `app.WithMaxBody(n)` | il limite del body, 1 MiB di default |
| `app.WithTLS(certFile, keyFile)` | HTTPS |

Poi su ogni op scegli i canali:

```go
s := app.New(
	app.WithTitle("Todo API"),
	app.WithHTTP(":8080"),
	app.WithCLI(), // todoapp todos get 1
	app.WithMCP(), // todoapp mcp: un server MCP su stdio
)
g := s.Group("todos")
g.Handle("get", todos.Get).
	Doc(app.Doc{Summary: "Get a todo", Errors: []error{ErrNotFound}}).
	Get("/{id}").CLI().MCP()
```

### Come si lancia

```txt
$ todoapp serve                      # HTTP su :8080
$ curl -s localhost:8080/todos/1
{"id":"1","title":"Buy milk"}

$ todoapp todos get 1                # lo stesso comando, dalla CLI
{"id":"1","title":"Buy milk"}
$ todoapp todos get 9; echo $?
TODO_NOT_FOUND: Todo not found: no todo with id "9"
1

$ todoapp mcp                        # MCP su stdio
```

- `todoapp serve` avvia HTTP. `todoapp <gruppo> <nome> argomenti` lancia un comando.
- `todoapp mcp` è MCP su stdio: il client avvia il processo e gli parla su stdin e stdout.
- `serve`, `mcp`, `help` e `version` sono riservati: un gruppo con uno di questi nomi è un errore all'avvio.
- `--plan` è un flag globale (vedi «Il piano»).
- Senza `WithCLI`, il binario avvia solo il server: `./todoapp` ascolta su :8080.

Il `.mcp.json` di Claude Code:

```json
{"mcpServers": {"todo": {"command": "todoapp", "args": ["mcp"], "env": {"TODO_TOKEN": "…"}}}}
```

Il client vede il tool `todos.get`, con un argomento `id`. `env` serve solo con l'auth: `TODO_TOKEN` è la variabile scelta con `TokenEnv` (vedi «Config dei canali»).

### Chi chiama via MCP

|  | MCP stdio | MCP via HTTP |
| --- | --- | --- |
| Chi | l'operatore, che ha il binario | l'agente dell'utente (Claude, ChatGPT, Cursor) |
| Credenziali | `TokenEnv` | il bearer token dell'utente |
| Plugin | quelli dell'op | gli stessi di HTTP |

### Cosa fa il core su MCP

- Segue la spec MCP 2026-07-28, senza sessioni: ogni richiesta si autentica da sola. Risponde anche ai client 2025-11-25.
- Ai client 2025-11-25 un output che è una lista arriva avvolto in `{items}`.
- Le annotazioni (`readOnlyHint`, `destructiveHint`) sono solo suggerimenti: la sicurezza la fanno plugin, `Need` e regole.
- Su HTTP controlla l'header `Origin`.
- Su stdio scrive su stdout solo messaggi MCP; i log vanno su stderr.
- `tools/list` mostra solo i tool che il chiamante può usare.
- Un errore del comando torna come risultato `isError` con il problem JSON. Un tool sconosciuto o una richiesta malformata sono errori di protocollo.
- Il risultato di un tool è un messaggio solo.

---

## Nomi, gruppi e catena

### La catena

```go
g := s.Group("todos") // /todos · todoapp todos … · tool todos.…
// prima nome e comando, poi i canali
g.Handle("get", todos.Get).
	Doc(app.Doc{Summary: "Get a todo", Errors: []error{ErrNotFound}}).
	Get("/{id}").CLI().MCP()
```

- `todos.Get` è il comando: la tua funzione Go. `Handle` la registra come op, con un nome.
- `Handle` prende i due tipi di comando: quelli che restituiscono `(Out, error)` e quelli che restituiscono solo `error`.
- Il nome completo è `todos.get`: è l'operationId nell'OpenAPI, il comando `todoapp todos get` e il tool MCP `todos.get`.
- I canali: `.Get`, `.Post`, `.Put`, `.Patch`, `.Delete(path)` per HTTP, poi `.CLI(opts...)`, `.MCP(opts...)` e `.Cron("0 8 * * *")`.
- Un'op senza canali è un errore all'avvio. Lo è anche un'op su un canale non acceso in `app.New`.
- I canali di un'op si scrivono solo qui, nel cablaggio dell'app (`main` o `newServer`). È l'unico modo per esporre un'op.
- `Doc` è il metadato dell'op e si scrive sempre: summary, descrizione, errori, effetto. Lo leggono `--help`, le descrizioni e gli schemi dei tool MCP e il piano. Il modulo `openapi`, se lo aggiungi, ne fa la spec.

### Gruppi

```go
g := s.Group("todos").Use(p.session, p.access.Need(TodosRead)) // path /todos, nomi todos.*, plugin per tutte le op
w := g.Group("").Use(p.access.Need(TodosWrite))                // senza nome né path: solo plugin
w.Handle("create", todos.Create).Post("/").CLI().MCP()         // todos.create, POST /todos
```

- Un gruppo dà alle sue op la prima parte del nome, il prefisso del path e i plugin.
- `g.Group("")` è un sottogruppo che non aggiunge né nome né path, solo plugin: eredita quelli del padre. Si usa quando alcune op del gruppo vogliono un plugin in più.
- `s.Handle(...)` registra un'op senza gruppo: `s.Handle("me", me)` si chiama `me`.

### Effetto

`Doc.Effect` dice cosa fa un'op: `app.Read`, `app.Write` o `app.Destructive`.

- Con una rotta HTTP si ricava dal metodo: GET è Read, DELETE è Destructive, gli altri sono Write.
- Un'op senza HTTP lo dichiara.
- Diventa le annotazioni MCP `readOnlyHint` e `destructiveHint`, e il piano lo stampa.

---

## Config dei canali

```go
s := app.New(
	app.WithHTTP(":8080"),
	app.WithCLI(channel.CLIConfig{TokenEnv: "TODO_TOKEN"}),
	app.WithMCP(channel.MCPConfig{Path: "/mcp", TokenEnv: "TODO_TOKEN"}),
)
```

| Config | Campo | A cosa serve |
| --- | --- | --- |
| `channel.CLIConfig` | `TokenEnv` | la variabile d'ambiente con il token che la CLI manda a ogni comando |
| `channel.MCPConfig` | `Path` | MCP anche via HTTP, su questo path della porta dell'app; senza `Path` c'è solo stdio |
| `channel.MCPConfig` | `TokenEnv` | come per la CLI, per MCP stdio |
| `channel.MCPConfig` | `Confirmations` | lo store condiviso degli stati di conferma, con più repliche |

- `app.WithCLI()` e `app.WithMCP()` senza config usano i default.
- I tipi di canale sono `channel.HTTP`, `channel.CLI`, `channel.MCP` e `channel.Cron` (tipo `channel.Kind`). Li usano i plugin.

### Conferma

`channel.Confirm(fn)` fa confermare a un umano prima di eseguire l'op. È un'opzione di `.CLI(...)` e `.MCP(...)`.

Dal back-office (vedi «Back-office»):

```go
// askDelete è la domanda per l'umano. Mai segreti nella domanda.
func askDelete(in todo.AdminDeleteTodo) string {
	return "Delete todo " + in.ID + " of org " + in.Org + "?"
}

adm.Handle("delete-todo", todos.AdminDelete).
	Doc(app.Doc{Summary: "Delete any todo", Effect: app.Destructive}).
	CLI().MCP(channel.Confirm(askDelete)) // conferma solo per l'agente
```

- Si sceglie per canale: qui conferma MCP, la CLI no.
- La funzione riceve l'input dell'op e restituisce la domanda. Gira dopo la validazione, subito prima del comando.
- All'avvio il core controlla che la funzione riceva il tipo dell'input dell'op.

| Canale | Cosa succede |
| --- | --- |
| CLI | chiede y/N; `--yes` per gli script |
| MCP | chiede la conferma al client (vedi sotto) |

Su MCP:

1. il server risponde «serve una conferma» con uno stato firmato;
2. il client chiede all'umano e ripete la chiamata con lo stato;
3. un client che non sa chiedere riceve un rifiuto, e non gira niente.

Lo stato è firmato con una chiave segreta (HMAC). Vale per un solo chiamante, una sola op e quegli argomenti, scade e si usa una volta sola. Se l'app gira su più server, metti in `channel.MCPConfig{Confirmations: …}` dove salvare gli stati già usati.

---

## Input

Ogni campo dell'input dice da dove arriva.

| Tag | Da dove arriva |
| --- | --- |
| `path:"id"` | un segmento del path |
| `query:"limit"` | la query string |
| `header:"If-Match"` | un header |
| `cookie:"theme"` | un cookie |
| `form:"email"` | un campo di un form |
| `json:"title"` | un campo del body JSON |
| `body:"raw"` | tutto il body: `[]byte` in memoria, o `io.Reader` come stream |
| `plugin:"users.impersonator"` | un valore preciso di un plugin |
| nessuno | lo fornisce un plugin, scelto per tipo (per esempio `User User`) |

```go
type UpdateTodo struct {
	User    User                    // senza tag: lo fornisce users.Session
	ID      string                  `path:"id"`
	Version int                     `header:"If-Match" validate:"required"`
	Title   *string                 `json:"title" validate:"omitempty,min=1,max=200"`
	Due     opt.Nullable[time.Time] `json:"due"` // assente, null o una data
}
```

- Un campo senza tag di tipo base (`string`, `int`…) è un errore all'avvio. Lo è anche un tipo senza tag che nessun plugin dell'op fornisce.
- Il body JSON riempie solo i campi con tag `json`. Gli altri campi non si possono scrivere dal body.
- Un puntatore è facoltativo. `default:"20"` dà un valore di default.
- `opt.Nullable[T]` distingue assente, null e valore: `IsUndefined()`, `IsNull()`, `Get()`.
- `If-Match` è un `int`. Con `validate:"required"`, se manca è 422.

### Utente facoltativo

```go
type StatusInput struct {
	User *User // senza credenziali: nil; credenziali sbagliate: 401
}
```

Il plugin di sessione restituisce `app.Absent(ErrUnauthenticated)` quando non ci sono credenziali. Con `*User` il campo vale nil, con `User` la richiesta riceve il 401.

### Body grezzo e stream

```go
// Webhook di Stripe: il body arriva così com'è, per controllare la firma.
type StripeEvent struct {
	Payload []byte `body:"raw"` // tutto il body, in memoria, fino al limite
	Sig     string `header:"Stripe-Signature"`
}

func (b *Billing) Stripe(c *app.Ctx[StripeEvent]) error {
	event, err := webhook.ConstructEvent(c.Input.Payload, c.Input.Sig, b.secret)
	if err != nil {
		return ErrBadSignature // 400 BILLING_BAD_SIGNATURE
	}
	return b.handle(c, event) // nil: 204
}

// Import: il body arriva come stream.
type ImportTodos struct {
	User User
	CSV  io.Reader `body:"raw"`
}
```

| Tipo del campo | HTTP | CLI | MCP |
| --- | --- | --- | --- |
| `[]byte` | il body | stdin, o `--body @file` | una stringa base64 nell'argomento |
| `io.Reader` | il body, letto mentre arriva | stdin, letto mentre arriva | la stringa base64, già in memoria |

- Su MCP gli argomenti sono un JSON solo. Per file grandi, passa un URL da cui scaricarli.
- `body:"raw"` e campi `json` nello stesso input sono un errore all'avvio.
- `app.WithMaxBody` vale per i due tipi. Un'op alza il suo limite con `.MaxBody(100 << 20)` nella catena.

### Lo stesso input su ogni canale

| Campo | HTTP | CLI | MCP |
| --- | --- | --- | --- |
| `path` | `/todos/1` | argomento posizionale: `todoapp todos get 1` | proprietà `id` |
| `query`, `header`, `json` | dove dice il tag | `--limit 10`, `--if-match 1`, `--title "Buy milk"` | proprietà dello stesso oggetto |
| `opt.Nullable` a null | `"due": null` | `--null due` | `"due": null` |
| `body:"raw"` | il body | stdin o `--body @file` | stringa base64 |
| senza tag | mai nel body | mai un flag | mai nello schema |

---

## Output ed errori

Un comando restituisce `(Out, error)`, oppure solo `error`.

```go
func (t *Todos) Get(c *app.Ctx[GetTodo]) (TodoView, error)        // con output
func (t *Todos) Delete(c *app.Ctx[DeleteTodo]) error              // senza output
func (t *Todos) Remind(c *app.Ctx[app.NoInput]) (Reminded, error) // senza input
```

| Canale | Con output | Solo `error` |
| --- | --- | --- |
| HTTP | 200, o 201 per un POST | 204 |
| CLI | il JSON su stdout | niente |
| MCP | `structuredContent`, più lo stesso JSON in un blocco di testo | un risultato vuoto |

- Per far rispondere 200 a un POST, metti `Doc.Status: http.StatusOK`.
- Un comando senza input riceve `*app.Ctx[app.NoInput]`.

### Errori

Gli errori seguono la RFC 9457 (il formato standard degli errori HTTP) e si chiamano problem.

```go
type QuotaExceeded struct {
	Limit int `json:"limit"`
}

var (
	ErrNotFound = problem.New(http.StatusNotFound, "TODO_NOT_FOUND", "Todo not found")
	ErrQuota    = problem.Typed[QuotaExceeded](http.StatusForbidden, "TODO_QUOTA_EXCEEDED", "Too many todos")
)

return TodoView{}, ErrNotFound.Detail("no todo with id %q", id)    // il detail di questa occorrenza
return TodoView{}, ErrQuota.With(QuotaExceeded{Limit: 100})        // dati tipizzati, anche nell'OpenAPI
return TodoView{}, problem.Invalid("title", `"inbox" is reserved`) // 422 su un campo
```

| Canale | Come esce un errore |
| --- | --- |
| HTTP | `application/problem+json` con `type`, `title`, `status`, `detail`, `instance`, `code` |
| CLI | `TODO_NOT_FOUND: Todo not found: …` su stderr; exit code 1 per un errore dichiarato, 2 per un input non valido, 70 per un errore interno |
| MCP | `isError: true` con il problem JSON |

- `instance` è lo stesso id della riga di log.
- `type` è la base di `app.WithProblemBase` più il codice in minuscolo, con i trattini: `https://todo.example/problems/todo-not-found`.
- `Doc.Errors` elenca gli errori dell'op. Quelli dei plugin li dichiara il plugin. 400, 422 e 500 ci sono sempre.

### Stream in uscita

Per tanti dati, il comando restituisce un `iter.Seq2[T, error]`, o un `io.Reader` per un file.

```go
type ExportTodos struct {
	User User
}

func (t *Todos) Export(c *app.Ctx[ExportTodos]) (iter.Seq2[Todo, error], error) {
	rows, err := t.store.Stream(c, t.pool, visible(c.Input.User)) // un cursore sul DB
	if err != nil {
		return nil, err // prima del primo elemento: un problem normale
	}
	return rows, nil
}
```

| Canale | `iter.Seq2` | `io.Reader` |
| --- | --- | --- |
| HTTP | un array JSON scritto elemento per elemento; NDJSON (una riga JSON per elemento) con `Accept: application/x-ndjson` | il body, con il Content-Type dell'op |
| CLI | una riga JSON per elemento | i byte su stdout |
| MCP | un messaggio solo: raccoglie gli elementi fino a un limite; oltre il limite è un errore | una risorsa con i byte in base64 |

- Un errore dopo il primo elemento: HTTP chiude la risposta a metà, la CLI esce con 1, il log registra l'errore.
- Con uno stream, `After` e `OnError` girano dopo l'ultimo elemento, o dopo l'errore a metà, e `Around` avvolge anche l'iterazione. Se un `After` fallisce a stream iniziato, l'errore va solo nel log.
- Il comando non vede il canale: restituisce lo stesso iteratore a tutti.

---

## Validazione

- Le regole sono quelle di go-playground/validator: `required`, `max=200`, `oneof=low high`. Il core le legge all'avvio.
- Una regola sbagliata blocca l'avvio.
- La stessa regola va nello schema MCP, in `--help` e, con il modulo `openapi`, nella spec.
- Le regole custom stanno nel comando, con `problem.Invalid`.

```json
{"type":"https://todo.example/problems/validation-failed","title":"Validation failed","status":422,
 "instance":"urn:uuid:…","code":"VALIDATION_FAILED",
 "errors":[
  {"detail":"must be at most 200 characters","code":"max","params":{"max":200},"pointer":"#/title"},
  {"detail":"is required","code":"required","in":"header","name":"If-Match"}]}
```

Per il body c'è `pointer`. Per path, query e header ci sono `in` e `name`. Su MCP c'è sempre `pointer`.

---

## Plugin

Un plugin lavora sulle richieste: fornisce valori tipizzati, fa controlli, e con il suo `Doc` dichiara security ed errori delle op dove gira.

```go
// nel modulo security: m è il *security.Module
m.RateLimit = &app.Plugin{
	Name:     "RateLimit",
	Channels: []channel.Kind{channel.HTTP, channel.MCP},    // non su CLI e cron
	Guard:    app.Guard(m.allow),                           // 429 se troppe richieste
	Doc:      app.Doc{Errors: []error{ErrTooManyRequests}}, // 429 e Retry-After nell'OpenAPI
}

// nel modulo authz: a è l'*authz.Authz[U], U è il tuo tipo utente
a.Grants = &app.Plugin{
	Name: "Grants",
	Provide: app.Provide1(func(c *app.Context, u U) (Grants, error) {
		return a.roles.Of(a.cfg.Role(u)), nil // i permessi del ruolo dell'utente
	}),
}
```

| Campo | A cosa serve |
| --- | --- |
| `Name` | il nome; piano, log e OpenAPI mostrano `namespace.Name`, per esempio `security.RateLimit` |
| `Namespace` | di default è il nome del pacchetto |
| `Channels` | su quali canali gira (`[]channel.Kind`); di default su tutti |
| `Provide` | un valore per tipo: `app.Provide(f)` con `f(c *app.Context) (T, error)`; `app.Provide1` e `app.Provide2` se `f` riceve anche uno o due valori di altri plugin |
| `Guard` | un controllo che rifiuta con un problem: `app.Guard(f)` con `f(c *app.Context) error`; `app.Guard1(f)` se `f` riceve anche il valore di un altro plugin: `f(c *app.Context, v T) error` |
| `Around` | `func(c *app.Context, next func(*app.Context) error) error`: avvolge il resto della catena |
| `After`, `OnError` | dopo il comando: `app.After(f)` con `f(c *app.Context) error` e `app.OnError(f)` con `f(c *app.Context, err error) error`; `app.After1` e `app.OnError1` se `f` riceve anche un valore `v T` |
| `Doc` | security ed errori: si aggiungono a quelli delle op dove gira, in `--help`, negli schemi MCP, nel piano e, se c'è il modulo `openapi`, nella spec |

`*app.Context` è il contesto della richiesta: implementa `context.Context` e ha `Request()` e `Log()`. `*app.Ctx[T]` lo contiene e aggiunge `Input T`.

### `c.Request()`

- Su HTTP è la richiesta HTTP.
- Su CLI e MCP stdio è una richiesta con solo `Authorization: Bearer <token>`, preso dalla variabile `TokenEnv`. Una libreria di auth la legge come una richiesta HTTP.
- Sul cron i plugin non ricevono una richiesta.

### Canali di un plugin

- `channel.MCP` vale per MCP su stdio e via HTTP. Le rotte di `s.Mount` contano come `channel.HTTP`.
- Su MCP stdio non c'è un IP: il rate limit conta tutto come un solo chiamante.
- Un plugin non gira sui canali che non dichiara. Se un input chiede un tipo su un canale dove nessuno lo fornisce, è un errore all'avvio (per esempio un'op `.Cron` con un campo `User`).

### Dove gira

Un plugin gira solo dove lo metti con `Use`.

```go
s.Use(p.obs.Trace, p.locale.Locale, p.sec.Headers, p.sec.CORS, p.sec.CSRF, p.sec.RateLimit) // tutta l'app
g := s.Group("todos").Use(p.session, p.access.Need(TodosRead))                              // il gruppo
w := g.Group("").Use(p.access.Need(TodosWrite))                                             // un sottogruppo senza nome: solo plugin
w.Handle("create", todos.Create).Use(p.sec.Limit(10, time.Minute)).Post("/")                // l'op
s.Group("webhooks").Handle("stripe", pay.Stripe).Post("/stripe")                            // niente sessione
```

- Un plugin non si toglie da un'op. Un'op che non lo vuole sta in un gruppo senza quel plugin.
- Lo stesso plugin messo due volte (app e gruppo) gira una volta, nella prima posizione.
- Due plugin che forniscono valori con lo stesso namespace nella stessa catena sono un errore all'avvio. `app.As("legacyauth", p)` dà a `p` il namespace `legacyauth`.
- Più plugin dello stesso pacchetto che non forniscono valori vanno bene: `p.access.Need(TodosRead)` sul gruppo e `p.access.Need(TodosWrite)` sul sottogruppo.

### Ordine

I plugin girano nell'ordine in cui li scrivi: app, poi gruppi dal più esterno, poi op. Dentro ogni `Use`, l'ordine degli argomenti. Il core non lo cambia.

- L'ordine di `s.Modules` conta solo per `Start` e `Stop`, mai per l'ordine dei plugin.
- La posizione di un `Use` rispetto a un `Handle` non conta.
- Un plugin che usa un valore prima di chi lo fornisce blocca l'avvio:

```txt
authz.Need(todos:read) needs User, provided by users.Session, which runs after it:
put users.Session before authz.Need in Use (main.go:66)
```

La catena di ogni op è questa:

```txt
plugin (Provide, Guard, Around)   prima di leggere il body: senza token è 401, anche con un body sbagliato
body e validazione
conferma                          solo se il canale ha channel.Confirm
comando
After / OnError                   in ordine inverso, prima di scrivere la risposta
```

- `Around` avvolge tutto quello che viene dopo. Il primo è il più esterno: trace e log vedono anche 401, 429 e 422.
- Se un `After` fallisce, il client riceve un 500.

---

## Moduli

Un modulo porta comandi, plugin e un ciclo di vita. È un valore Go qualsiasi, con questi metodi, tutti facoltativi.

| Metodo | Quando gira | A cosa serve |
| --- | --- | --- |
| `Setup(s *app.Server) error` | all'avvio, prima dei controlli | controlla la config |
| `Start(ctx) error` | prima di servire, nell'ordine di `s.Modules` | si connette, scalda le cache, avvia i lavori in background |
| `Stop(ctx) error` | alla chiusura e su SIGTERM, in ordine inverso | svuota e chiude |

Non ce ne sono altri. `app.Setupper`, `app.Starter` e `app.Stopper` fanno controllare le firme al compilatore.

Database, mail e la tua logica non sono moduli: sono dipendenze che passi ai costruttori in `main`, come `NewTodos(pool, mailer)`.

### Usare un modulo

```go
sec := security.New(security.Config{CORS: []string{"https://todo.example"}})
s.Modules(obs, sec)                                   // Setup, Start e Stop
s.Use(sec.Headers, sec.CORS, sec.CSRF, sec.RateLimit) // i suoi plugin, dove vuoi tu
```

- La config si passa con una struct (`security.Config{…}`) o con opzioni `With*`. Una config vuota usa i default.
- Un modulo che non passi a `s.Modules` è spento. Vale anche per `openapi`: senza il modulo non c'è nessuna spec.
- I plugin di un modulo sono campi, e girano solo dove li metti con `Use`. Per sostituirne uno, metti il tuo al suo posto.
- Se un modulo dipende da un altro, lo riceve nel costruttore, in `main`.
- Se uno `Start` fallisce, i moduli già partiti si fermano in ordine inverso.

### I comandi di un modulo

Un modulo non registra op. I suoi comandi sono metodi, e li registri tu in `main`, come i tuoi. Qui `cleanup` è un modulo tuo:

```go
locale := i18n.New(i18n.Config{Default: "it", Catalog: translations})
cl := cleanup.New(pool, cleanup.Config{Days: 30}) // cancella le righe segnate come eliminate da più di 30 giorni
s.Modules(locale, cl)

s.Group("i18n").Handle("missing", locale.Missing).
	Doc(app.Doc{Summary: "List the missing translations", Effect: app.Read}).
	CLI()
s.Group("jobs").Handle("purge", cl.Purge).
	Doc(app.Doc{Summary: "Purge old soft-deleted rows", Effect: app.Destructive}).
	Cron("0 3 * * *").CLI()
```

- Sono op come le altre: ricevono i plugin di `s.Use` e del gruppo, e il piano le mostra.
- Senza HTTP, l'effetto si dichiara in `Doc.Effect`.
- I parametri di un job, come `Days`, stanno nella config del modulo. `.Cron` prende solo l'orario.
- Le rotte di una libreria, come quelle di Limen su `/auth/`, le monti in `main` con `s.Mount`.
- Il modulo `openapi` pubblica da solo `/openapi.json` e, con `UI`, la sua pagina: sono rotte di documentazione, non op.

### Scrivere un modulo

Lo scheletro del modulo security:

```go
package security

type Config struct {
	CORS      []string // origini ammesse
	RateLimit Limit    // se vuoto: 300 al minuto per IP
}

type Module struct {
	Headers, CORS, CSRF, RateLimit *app.Plugin

	cfg     Config
	buckets *buckets // i contatori del rate limit, in memoria
	stop    context.CancelFunc
}

// un metodo con la firma sbagliata non compila
var (
	_ app.Setupper = (*Module)(nil)
	_ app.Starter  = (*Module)(nil)
	_ app.Stopper  = (*Module)(nil)
)

func New(cfg Config) *Module {
	m := &Module{cfg: cfg, buckets: newBuckets(cfg.RateLimit)}
	m.RateLimit = &app.Plugin{
		Name:     "RateLimit",
		Channels: []channel.Kind{channel.HTTP, channel.MCP},
		Guard:    app.Guard(m.allow),
		Doc:      app.Doc{Errors: []error{ErrTooManyRequests}},
	}
	// … Headers, CORS e CSRF allo stesso modo
	return m
}

func (m *Module) Setup(s *app.Server) error {
	for _, o := range m.cfg.CORS {
		if !isOrigin(o) {
			return fmt.Errorf("security: bad CORS origin %q, want scheme://host[:port]", o)
		}
	}
	return nil
}

// isOrigin accetta solo http(s)://host[:port], senza path, query o fragment.
func isOrigin(o string) bool {
	u, err := url.Parse(o)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" &&
		(u.Path == "" || u.Path == "/") && u.RawQuery == "" && u.Fragment == ""
}

// Start avvia la pulizia dei contatori vecchi; Stop la ferma.
func (m *Module) Start(ctx context.Context) error {
	ctx, m.stop = context.WithCancel(context.Background())
	go m.buckets.sweep(ctx, time.Minute)
	return nil
}

func (m *Module) Stop(context.Context) error {
	m.stop()
	return nil
}
```

---

## Auth

L'auth è un plugin tuo, con la libreria che vuoi (qui Limen). Fornisce il tuo `User` e rifiuta chi non è autenticato. Il file completo è `user.go` nell'esempio completo.

```go
// Session dice chi chiama, con Limen.
func Session(l *limen.Limen) *app.Plugin {
	return &app.Plugin{
		Name: "Session",
		// senza Namespace vale main, il nome del pacchetto
		Namespace: "users",
		Channels:  []channel.Kind{channel.HTTP, channel.CLI, channel.MCP}, // il cron non ha un chiamante
		Doc: app.Doc{
			Security: []app.Security{app.CookieAuth("ssid"), app.BearerAuth()},
			Errors:   []error{ErrUnauthenticated}, // 401 con WWW-Authenticate nell'OpenAPI
		},
		Provide: app.Provide(func(c *app.Context) (User, error) {
			r := c.Request() // su CLI e MCP stdio: solo Authorization, da TokenEnv
			if !hasCredentials(r) {
				return User{}, app.Absent(ErrUnauthenticated) // nessuna credenziale: *User è nil, User è 401
			}
			s, err := l.GetSession(r)
			switch {
			case errors.Is(err, limen.ErrSessionNotFound), // token sconosciuto, falso o revocato
				errors.Is(err, limen.ErrSessionExpired),
				errors.Is(err, limen.ErrSessionInvalid):
				return User{}, ErrUnauthenticated
			case err != nil:
				return User{}, err // 500, con il log
			}
			return userFromLimen(c, s)
		}),
	}
}
```

In `main`:

```go
session := Session(lim)
s.Mount("/auth/", lim.Handler())   // le rotte di Limen: sign-in, sign-up, organizzazioni
g := s.Group("todos").Use(session) // le op che vogliono un utente
```

- I comandi importano solo il tuo `User`. Per cambiare libreria, riscrivi `Session` e una riga in `main`.
- Se Limen rinnova la sessione, il plugin scrive il cookie nuovo (non mostrato).
- Le rotte di Limen non hanno la sessione, ma hanno i plugin dell'app: trace, CORS, CSRF e rate limit girano anche su `/auth/sign-in`.
- L'org attiva e il ruolo stanno nel tuo `User`: li mette `userFromLimen`.

### Credenziali su ogni canale

| Canale | Credenziale |
| --- | --- |
| HTTP | cookie o `Authorization: Bearer` |
| CLI e MCP stdio | la variabile di `TokenEnv`, messa dal core in `Authorization` di `c.Request()` |
| MCP via HTTP | `Authorization: Bearer` |
| cron | nessuna: il plugin non gira |

- Senza `TokenEnv`, CLI e MCP stdio non hanno credenziali: `User` dà 401 e `*User` è nil.
- Un agente usa un token bearer di Limen, che gli dà l'utente. L'agente ha i permessi del ruolo dell'utente.

---

## Authorization

Due livelli:

1. il permesso dell'op: chi chiama può usare `todos.create`. Non legge il database;
2. la regola sulla riga: chi chiama può modificare questo todo. Serve il todo caricato.

### Permessi delle op

```go
var (
	TodosRead  = authz.Perm("todos:read") // nomi stabili, come i codici dei problem
	TodosWrite = authz.Perm("todos:write")
)

var roles = authz.Roles{
	"viewer": {TodosRead},
	"member": {TodosRead, TodosWrite},
	"admin":  {TodosRead, TodosWrite},
}

access := authz.New(authz.Config[User]{
	Roles: roles,
	Role:  func(u User) string { return u.Role }, // dove sta il ruolo nel tuo User
})
s.Modules(access)

g := s.Group("todos").Use(session, access.Need(TodosRead))
w := g.Group("").Use(access.Need(TodosWrite))
w.Handle("create", todos.Create).Post("/").CLI().MCP()
```

`Need` dà:

- 403 `PERMISSION_DENIED` se il ruolo non ha il permesso;
- con il modulo `openapi`, nella spec di `todos.create`: `security: [{cookieAuth: [todos:read, todos:write]}, {bearerAuth: [todos:read, todos:write]}]`, `x-permissions` e il 403;
- in `--help`, le op che non puoi chiamare segnate;
- in `tools/list`, solo i tool che puoi usare.

Altro:

- I permessi sono al massimo 64. Oltre è un errore all'avvio.
- `p.access.Grants` fornisce `authz.Grants`, i permessi di chi chiama. L'op `me` dell'esempio li restituisce con `Grants.Names()`.
- `Need` prima della sessione, o su un'op del cron, è un errore all'avvio. Un permesso che nessun ruolo concede è un warning.

### Regole sulla riga

```go
var (
	ErrNotTheOwner = problem.New(http.StatusForbidden, "TODO_NOT_THE_OWNER", "This todo is not yours")
	ErrLocked      = problem.New(http.StatusConflict, "TODO_LOCKED", "This todo is locked")
)

func isOwner(u User, t *Todo) bool      { return t.Owner == u.ID }
func isUnlocked(_ User, t *Todo) bool   { return !t.Locked }
func ownerOrAdmin(u User, t *Todo) bool { return t.Owner == u.ID || u.Role == "admin" }

var (
	canUpdate = authz.Rule("update", authz.Require(isOwner, ErrNotTheOwner), authz.Require(isUnlocked, ErrLocked))
	canDelete = authz.Rule("delete", authz.Require(ownerOrAdmin, ErrNotTheOwner))
	todoCan   = authz.Set(canUpdate, canDelete) // le chiavi di "can"
)
```

Nel comando:

```go
if err := canUpdate.Check(in.User, todo); err != nil {
	return err // 403 TODO_NOT_THE_OWNER o 409 TODO_LOCKED
}
```

La stessa regola dà alla UI il verdetto: `ALLOWED` o il codice del rifiuto.

```go
type TodoView struct {
	Todo
	Can authz.Can[*Todo] `json:"can"`
}

func view(u User, t *Todo) TodoView {
	return TodoView{Todo: *t, Can: todoCan.Verdicts(u, t)}
}
```

```json
{"id":"42","owner":"alice","title":"Milk","done":false,"locked":true,"version":1,"can":{"update":"TODO_LOCKED","delete":"ALLOWED"}}
```

```ts
// client generato da /openapi.json (modulo openapi)
type TodoView = {
  id: string; title: string; owner: string; // … gli altri campi di Todo
  can: { update: 'ALLOWED' | 'TODO_NOT_THE_OWNER' | 'TODO_LOCKED'; delete: 'ALLOWED' | 'TODO_NOT_THE_OWNER' };
};
```

- I codici di un verdetto sono quelli delle sue regole.
- `canUpdate.Errors()` restituisce un solo `error` con tutti i rifiuti della regola. Va in `Doc.Errors`, che lo espande.
- Lo schema di `can` viene dall'unico `Set` su `*Todo`. Due `Set` sullo stesso tipo sono un errore all'avvio.
- Un `Set` contiene al massimo 16 regole.

### Un'altra org è un 404

Il filtro per org sta nella query: `WHERE org = $1 AND id = $2`. La riga di un'altra org risponde 404, mai 403. Le regole girano solo su righe dell'org giusta.

### Liste

Il filtro della lista si scrive accanto alla regola. `authztest.Agree` controlla che vadano d'accordo.

```go
// canView è la regola; visible è lo stesso filtro, per la query.
var canView = authz.Rule("view", authz.Require(func(u User, t *Todo) bool {
	return t.Org == u.Org && (u.Role == "admin" || t.Owner == u.ID)
}, ErrNotFound))

func visible(u User) Filter {
	if u.Role == "admin" {
		return Filter{Org: u.Org}
	}
	return Filter{Org: u.Org, Owner: u.ID}
}

func TestVisibleMatchesCanView(t *testing.T) {
	authztest.Agree(t, canView, visible, fixtureUsers, fixtureTodos, Filter.Match)
}
```

La lista fa una query sola, poi calcola i verdetti sui dati già caricati.

### Agenti

Un agente passa dagli stessi plugin di HTTP. Un'op senza `.MCP()` per lui non esiste: nell'esempio, `todos.delete` non è su MCP.

---

## Moduli pronti

### observability

```go
obs := observability.New(observability.Config{
	Service:        "todo",
	Addr:           ":9090",                               // sonde e metriche, su una porta sua
	TrustedProxies: []string{"10.0.0.0/8"},                // da chi accettare traceparent
	Ready:          observability.Checks{"db": pool.Ping}, // i controlli di /readyz
})
s.Modules(obs)
s.Use(obs.Trace) // di solito per primo
```

- `obs.Trace` è un `Around` su tutti i canali: trace, metriche e una riga di log per chiamata, anche sulle rotte montate.
- Sulla porta del modulo, senza plugin: `/livez`, `/readyz`, `/healthz` e `/metrics`.
- `/livez` risponde 200 finché il processo gira. `/healthz` è un alias di `/livez`.
- `/readyz` chiama i controlli di `Ready`, con una cache di circa 1 s. Se il DB non risponde, Kubernetes non manda traffico alla replica, ma non la riavvia.
- I controlli li scegli tu in `main`.
- Non esporre `:9090` su internet. Lascialo raggiungibile solo da dentro il cluster, per Prometheus.
- L'id della richiesta è lo stesso `instance` dei problem.
- `traceparent` si accetta solo da `TrustedProxies`.
- Sulla CLI, le trace partono prima che il processo esca.

### security

```go
sec := security.New(security.Config{
	CORS:      []string{"https://todo.example"},
	RateLimit: security.PerIP(300, time.Minute),
})
s.Modules(sec)
s.Use(sec.Headers, sec.CORS, sec.CSRF, sec.RateLimit)
```

- I quattro plugin girano su HTTP e MCP. Con `security.Config{}` nessuna origine è ammessa, e il limite è 300 richieste al minuto per IP.
- Sull'app coprono anche MCP via HTTP e le rotte di Limen.
- CSRF usa `http.CrossOriginProtection` di Go. Le richieste che non vengono da un browser passano, webhook compresi.
- Le origini di `CORS` sono fidate anche per CSRF.
- `sec.Limit(n, per)` è un limite in più, per un gruppo o un'op.
- `security.PerUser` limita per utente, e va dopo la sessione: `g.Use(session, security.PerUser(sec, func(u User) string { return u.ID }))`.

### i18n

```go
locale := i18n.New(i18n.Config{Default: "it", Catalog: translations}) // translations è un embed.FS
s.Modules(locale)
s.Use(obs.Trace, locale.Locale) // subito dopo obs.Trace
```

- `locale.Locale` gira su ogni canale. Su HTTP legge `Accept-Language`, sulla CLI `LANG` e `LC_ALL`. MCP e cron usano la lingua di default.
- Traduce `title`, `detail` e i messaggi di validazione. Mai `type` e `code`.
- Mettilo subito dopo `obs.Trace`: anche 401 e 429 escono tradotti.
- `locale.Missing` è un comando: elenca le traduzioni mancanti (vedi «I comandi di un modulo»).

### openapi

È un modulo come gli altri: senza `s.Modules(docs)` l'app non ha OpenAPI.

```go
docs := openapi.New(openapi.Config{UI: "/docs"}) // la UI su /docs
s.Modules(docs)                                  // /openapi.json e /docs, senza sessione
```

- Pubblica `/openapi.json`. Con `UI` pubblica anche la UI, su quel path. Con `openapi.Config{}` c'è solo `/openapi.json`.
- La spec viene dagli stessi dati degli altri canali: il `Doc` delle op, i tag, il `Doc` dei plugin e `Need`.

---

## Il piano

`todoapp --plan` stampa:

- i moduli, nell'ordine di `Start`;
- la catena dell'app, con file e riga;
- la catena di ogni op: file e riga dei `Use`, status, effetto, canali e da dove arrivano i campi;
- le rotte HTTP senza sessione obbligatoria;
- cosa espone ogni canale.

```txt
$ todoapp --plan
moduli (Start in quest'ordine, Stop al contrario)
  observability → i18n → security → authz → openapi

app [main.go:52]
  observability.Trace → i18n.Locale → security.Headers → security.CORS → security.CSRF → security.RateLimit

todos.create        POST /todos → 201 · Write (da POST) · CLI · MCP
  app → users.Session [main.go:66] → authz.Need(todos:read) [main.go:66] → authz.Need(todos:write) [main.go:76]
  → body, validate → Todos.Create
  campi: User ← users.Session

todos.list          GET /todos → 200 · Read (da GET) · CLI · MCP
  app → users.Session → authz.Need(todos:read) → validate → Todos.List

jobs.remind         cron 0 8 * * * · Write (dichiarato)
  observability.Trace → i18n.Locale → Todos.Remind      (security.*: non sul cron)

senza sessione obbligatoria
  GET  /status              main.go:56    User facoltativo (*User)
  POST /webhooks/stripe     main.go:94    la firma la controlla il comando
  /auth/                    main.go:54    rotte di Limen
  GET  /docs, /openapi.json openapi       documentazione

canali
  HTTP  status · me · todos.list · todos.get · todos.create · todos.update · todos.delete · webhooks.stripe
  CLI   me · todos.list · todos.get · todos.create · todos.update · todos.delete
  MCP   me · todos.list · todos.get · todos.create · todos.update
  cron  jobs.remind
```

- La riga `MCP` sono i tool che vedono gli agenti.
- `todoapp --plan --check` confronta il piano con `testdata/plan.txt`, lo stesso file di `TestPlan`, e fallisce se è cambiato. Si usa in CI.
- Un'op nuova senza sessione cambia il file, e si vede in code review.
- All'avvio il server logga la sezione «senza sessione obbligatoria».

---

## Back-office

Il back-office è un altro server, in un altro binario, con il suo tipo di utente: `Staff`. Sta su una rete interna. I tool admin non sono sul server degli utenti.

I comandi stanno nel pacchetto `todo`, usato dai due binari, con `NewTodos` e `NewSMTP` esportati.

```go
// todo/admin.go: i comandi dello staff
package todo

import "github.com/gowuwu/gowuwu/app"

type Staff struct {
	ID    string `json:"id"`
	Email string `json:"email"`
}

type StatsInput struct {
	Staff Staff // senza tag: lo fornisce staffSession
}

type Stats struct {
	Todos int `json:"todos"`
	Orgs  int `json:"orgs"`
}

type AdminDeleteTodo struct {
	Staff Staff
	Org   string `json:"org" validate:"required"`
	ID    string `json:"id" validate:"required"`
}

func (t *Todos) Stats(c *app.Ctx[StatsInput]) (Stats, error) {
	return t.store.Stats(c, t.pool)
}

// AdminDelete cancella un todo di qualsiasi org.
func (t *Todos) AdminDelete(c *app.Ctx[AdminDeleteTodo]) error {
	return t.store.Delete(c, t.pool, c.Input.Org, c.Input.ID)
}
```

```go
// cmd/backoffice/main.go
package main

import (
	"context"
	"log"
	"os"

	"github.com/gowuwu/gowuwu/app"
	"github.com/gowuwu/gowuwu/channel"
	"github.com/gowuwu/gowuwu/observability"
	"github.com/jackc/pgx/v5/pgxpool"

	"todoapp/audit"
	"todoapp/todo"
)

// askDelete è la domanda per l'umano. Mai segreti nella domanda.
func askDelete(in todo.AdminDeleteTodo) string {
	return "Delete todo " + in.ID + " of org " + in.Org + "?"
}

func main() {
	pool, err := pgxpool.New(context.Background(), os.Getenv("DATABASE_URL"))
	if err != nil {
		log.Fatal(err)
	}
	todos := todo.NewTodos(pool, todo.NewSMTP(os.Getenv("SMTP_URL"))) // gli stessi comandi dell'app
	obs := observability.New(observability.Config{Service: "todo-backoffice", Addr: ":9091"})

	s := app.New(
		app.WithTitle("Todo back-office"),
		app.WithHTTP("10.0.0.5:9443"), // rete interna
		app.WithTLS("/etc/tls/backoffice.crt", "/etc/tls/backoffice.key"),
		app.WithCLI(channel.CLIConfig{TokenEnv: "STAFF_TOKEN"}),
		app.WithMCP(channel.MCPConfig{Path: "/mcp"}),
	)
	s.Modules(obs)
	s.Use(obs.Trace, staffSession(os.Getenv("OIDC_ISSUER")), audit.Log)

	adm := s.Group("admin")
	adm.Handle("stats", todos.Stats).
		Doc(app.Doc{Summary: "Count todos and orgs", Effect: app.Read}).
		CLI().MCP()
	adm.Handle("delete-todo", todos.AdminDelete).
		Doc(app.Doc{Summary: "Delete any todo", Effect: app.Destructive}).
		CLI().MCP(channel.Confirm(askDelete)) // conferma solo per l'agente

	err = s.Run()
	pool.Close()
	if err != nil {
		log.Fatal(err)
	}
}
```

- `staffSession` è un plugin tuo, come `Session`, e fornisce `Staff`. `audit.Log` è un plugin tuo che registra chi ha fatto cosa.
- `Staff` è un altro tipo: un comando dello staff non riceve mai un `User`.

---

## Test

### Il comando da solo

`app.Call` chiama il comando senza canali e senza plugin. I valori dei plugin li scrivi nell'input. `pgtest.New`, `seedTodo`, `fakeMailer`, `fixtureUsers` e `fixtureTodos` sono helper tuoi, non mostrati.

```go
var (
	alice  = User{ID: "alice", Email: "alice@example.com", Org: "acme", Role: "member"}
	viewer = User{ID: "vera", Email: "vera@example.com", Org: "acme", Role: "viewer"}
)

func TestLockedTodoCannotChange(t *testing.T) {
	pool := pgtest.New(t) // un database nuovo per il test
	todos := NewTodos(pool, fakeMailer{})
	todo := seedTodo(t, pool, Todo{Org: "acme", Owner: "alice", Locked: true})

	title := "Oat milk"
	_, err := app.Call(todos.Update, UpdateTodo{User: alice, ID: todo.ID, Version: 1, Title: &title})
	if !errors.Is(err, ErrLocked) {
		t.Fatalf("err = %v, want ErrLocked", err)
	}
}
```

### Il cablaggio

Moduli e plugin veri, HTTP vero con `s.Handler()`, sessione finta con `apptest.Tokens`.

```go
func TestWiring(t *testing.T) {
	pool := pgtest.New(t)
	s := newServer(NewTodos(pool, fakeMailer{}), billing.New("whsec_test"), testParts())
	if err := s.Check(); err != nil { // gli stessi controlli di s.Run
		t.Fatal(err)
	}
	h := s.Handler()

	if w := send(h, "POST /todos", "", `{}`); w.Code != http.StatusUnauthorized {
		t.Fatalf("no token: %d, want 401 before 422", w.Code)
	}
	if w := send(h, "POST /todos", "viewer", `{"title":"x"}`); w.Code != http.StatusForbidden {
		t.Fatalf("viewer create: %d, want 403 PERMISSION_DENIED", w.Code)
	}
	if w := send(h, "GET /status", "", ""); w.Code != http.StatusOK {
		t.Fatalf("status without token: %d, want 200", w.Code)
	}
}

func testParts() Parts {
	return Parts{
		obs:     observability.New(observability.Config{Service: "test", Addr: ":0"}),
		locale:  i18n.New(i18n.Config{Default: "it", Catalog: translations}),
		sec:     security.New(security.Config{}),
		access:  authz.New(authz.Config[User]{Roles: roles, Role: func(u User) string { return u.Role }}),
		docs:    openapi.New(openapi.Config{UI: "/docs"}),
		session: apptest.Tokens("users", map[string]User{"alice": alice, "viewer": viewer}), // "Bearer alice"
		authAPI: http.NotFoundHandler(),
	}
}

// send manda una richiesta all'handler, con un token se c'è.
func send(h http.Handler, route, token, body string) *httptest.ResponseRecorder {
	method, path, _ := strings.Cut(route, " ")
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}
```

`apptest.Tokens("users", …)` è un plugin finto con namespace `users`: `Bearer alice` dà l'utente `alice`.

### Il piano

```go
func TestPlan(t *testing.T) {
	s := newServer(NewTodos(pgtest.New(t), fakeMailer{}), billing.New("whsec_test"), testParts())
	apptest.Golden(t, "testdata/plan.txt", s.Plan().String()) // go test -update riscrive il file
}
```

### Un modulo

`apptest.Start` avvia un'app finta con solo quel modulo. `a.Ping(plugin)` è un'op finta su HTTP con solo quel plugin.

```go
func TestRateLimit(t *testing.T) {
	sec := security.New(security.Config{RateLimit: security.PerIP(2, time.Minute)})
	a := apptest.Start(t, sec) // Setup, controlli e Start; Stop in t.Cleanup
	ping := a.Ping(sec.RateLimit)
	for i, want := range []int{200, 200, 429} {
		if w := ping(); w.Code != want {
			t.Fatalf("request %d: %d, want %d", i+1, w.Code, want)
		}
	}
}
```

---

## Esempio completo

Un'app con Limen e organizzazioni, authorization, security, observability, i18n e OpenAPI, su HTTP, CLI, MCP e cron. Tre file: `main.go` (moduli e cablaggio), `user.go` (l'unico che conosce Limen) e `todos.go` (la feature).

Non sono mostrati:

- `store.go`, il SQL: `Store`, `NewStore`, `Filter`, `DBTX`, `DueToday` (elementi con `Email` e `Title`), `Stream` e `Stats`;
- `translations`, l'`embed.FS` con le traduzioni;
- `newSMTP`, che restituisce un `Mailer`;
- `activeMember`;
- il pacchetto `billing`.

### main.go

```go
package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/gowuwu/gowuwu/app"
	"github.com/gowuwu/gowuwu/authz"
	"github.com/gowuwu/gowuwu/channel"
	"github.com/gowuwu/gowuwu/i18n"
	"github.com/gowuwu/gowuwu/observability"
	"github.com/gowuwu/gowuwu/openapi"
	"github.com/gowuwu/gowuwu/security"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/thecodearcher/limen"
	"github.com/thecodearcher/limen/plugins/credentialpassword"
	"github.com/thecodearcher/limen/plugins/organization"
	"github.com/thecodearcher/limen/sqladapter"

	"todoapp/billing"
)

// Parts sono i moduli e i pezzi che i test sostituiscono.
type Parts struct {
	obs     *observability.Module
	locale  *i18n.Module
	sec     *security.Module
	access  *authz.Authz[User]
	docs    *openapi.Module
	session *app.Plugin  // users.Session: Limen in produzione, token finti nei test
	authAPI http.Handler // le rotte di Limen
}

// newServer è il cablaggio: lo usano main e i test.
func newServer(todos *Todos, pay *billing.Billing, p Parts) *app.Server {
	s := app.New(
		app.WithTitle("Todo API"),
		app.WithVersion("1.0.0"),
		app.WithHTTP(":8080"),
		app.WithCLI(channel.CLIConfig{TokenEnv: "TODO_TOKEN"}),
		app.WithMCP(channel.MCPConfig{Path: "/mcp", TokenEnv: "TODO_TOKEN"}),
		app.WithCron(),
		app.WithProblemBase("https://todo.example/problems/"),
	)
	s.Modules(p.obs, p.locale, p.sec, p.access, p.docs) // Start in quest'ordine, Stop al contrario

	// su ogni op e rotta dell'app, in quest'ordine
	s.Use(p.obs.Trace, p.locale.Locale, p.sec.Headers, p.sec.CORS, p.sec.CSRF, p.sec.RateLimit)

	s.Mount("/auth/", p.authAPI) // sign-in, sign-up, organizzazioni: senza sessione

	s.Handle("status", status).
		Use(p.session). // con *User nell'input: anche senza token
		Doc(app.Doc{Summary: "Is the service up"}).
		Get("/status")

	s.Handle("me", me).
		Use(p.session, p.access.Grants).
		Doc(app.Doc{Summary: "Who am I and what can I do"}).
		Get("/me").CLI().MCP()

	g := s.Group("todos").Use(p.session, p.access.Need(TodosRead))

	g.Handle("list", todos.List).
		Doc(app.Doc{Summary: "List the todos I can see"}).
		Get("/").CLI().MCP()

	g.Handle("get", todos.Get).
		Doc(app.Doc{Summary: "Get a todo", Errors: []error{ErrNotFound}}).
		Get("/{id}").CLI().MCP()

	w := g.Group("").Use(p.access.Need(TodosWrite)) // solo il permesso in più

	w.Handle("create", todos.Create).
		Doc(app.Doc{Summary: "Create a todo in my org"}).
		Post("/").CLI().MCP()

	w.Handle("update", todos.Update).
		Doc(app.Doc{
			Summary:     "Change title or due date",
			Description: "Send only the fields to change; due: null removes the due date. If-Match must be the current version.",
			Errors:      []error{ErrNotFound, ErrChanged, canUpdate.Errors()},
		}).
		Patch("/{id}").CLI().MCP()

	w.Handle("delete", todos.Delete).
		Doc(app.Doc{Summary: "Delete a todo", Errors: []error{ErrNotFound, canDelete.Errors()}}).
		Delete("/{id}").CLI() // niente MCP: un agente non cancella

	s.Group("webhooks").Handle("stripe", pay.Stripe).
		Doc(app.Doc{Summary: "Stripe events", Errors: []error{billing.ErrBadSignature}}).
		Post("/stripe") // niente sessione: la firma la controlla il comando

	s.Group("jobs").Handle("remind", todos.Remind).
		Doc(app.Doc{Summary: "Email the todos due today", Effect: app.Write}).
		Cron("0 8 * * *")

	return s
}

func main() {
	pool, err := pgxpool.New(context.Background(), os.Getenv("DATABASE_URL"))
	if err != nil {
		log.Fatal(err)
	}

	lim, err := limen.New(&limen.Config{
		BaseURL:  "https://todo.example",
		Secret:   []byte(os.Getenv("AUTH_SECRET")),
		Database: sqladapter.NewPostgreSQL(stdlib.OpenDBFromPool(pool)),
		Plugins:  []limen.Plugin{credentialpassword.New(), organization.New()},
		// non mostrati: BasePath "/auth" e i token bearer per CLI e MCP
	})
	if err != nil {
		log.Fatal(err)
	}

	p := Parts{
		obs: observability.New(observability.Config{
			Service: "todo",
			Addr:    ":9090",
			Ready:   observability.Checks{"db": pool.Ping}, // /readyz
		}),
		locale: i18n.New(i18n.Config{Default: "it", Catalog: translations}),
		sec: security.New(security.Config{
			CORS:      []string{"https://todo.example"},
			RateLimit: security.PerIP(300, time.Minute),
		}),
		access:  authz.New(authz.Config[User]{Roles: roles, Role: func(u User) string { return u.Role }}),
		docs:    openapi.New(openapi.Config{UI: "/docs"}),
		session: Session(lim),
		authAPI: lim.Handler(),
	}

	todos := NewTodos(pool, newSMTP(os.Getenv("SMTP_URL")))
	pay := billing.New(os.Getenv("STRIPE_WEBHOOK_SECRET"))

	err = newServer(todos, pay, p).Run()
	pool.Close()
	if err != nil {
		log.Fatal(err)
	}
}

// status è pubblica: con un token sa anche chi sei.
type StatusInput struct {
	User *User // facoltativo: senza token nil, token sbagliato 401
}

type Status struct {
	OK       bool `json:"ok"`
	SignedIn bool `json:"signedIn"`
}

func status(c *app.Ctx[StatusInput]) (Status, error) {
	return Status{OK: true, SignedIn: c.Input.User != nil}, nil
}

type MeInput struct {
	User   User
	Grants authz.Grants // senza tag: lo fornisce authz.Grants
}

type Me struct {
	User        User     `json:"user"`
	Permissions []string `json:"permissions"`
}

func me(c *app.Ctx[MeInput]) (Me, error) {
	return Me{User: c.Input.User, Permissions: c.Input.Grants.Names()}, nil
}
```

### user.go

```go
package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/gowuwu/gowuwu/app"
	"github.com/gowuwu/gowuwu/channel"
	"github.com/gowuwu/gowuwu/problem"
	"github.com/thecodearcher/limen"
)

// User è chi usa l'app. I comandi vedono solo questo.
type User struct {
	ID    string `json:"id"`
	Email string `json:"email"`
	Org   string `json:"org"`  // l'org attiva
	Role  string `json:"role"` // viewer, member o admin nell'org attiva
}

var ErrUnauthenticated = problem.New(http.StatusUnauthorized, "UNAUTHENTICATED", "Sign in to continue")

// Session dice chi chiama, con Limen.
func Session(l *limen.Limen) *app.Plugin {
	return &app.Plugin{
		Name: "Session",
		// senza Namespace vale main, il nome del pacchetto
		Namespace: "users",
		Channels:  []channel.Kind{channel.HTTP, channel.CLI, channel.MCP}, // il cron non ha un chiamante
		Doc: app.Doc{
			Security: []app.Security{app.CookieAuth("ssid"), app.BearerAuth()},
			Errors:   []error{ErrUnauthenticated}, // 401 con WWW-Authenticate nell'OpenAPI
		},
		Provide: app.Provide(func(c *app.Context) (User, error) {
			r := c.Request() // su CLI e MCP stdio: solo Authorization, da TokenEnv
			if !hasCredentials(r) {
				return User{}, app.Absent(ErrUnauthenticated) // nessuna credenziale: *User è nil, User è 401
			}
			s, err := l.GetSession(r)
			switch {
			case errors.Is(err, limen.ErrSessionNotFound), // token sconosciuto, falso o revocato
				errors.Is(err, limen.ErrSessionExpired),
				errors.Is(err, limen.ErrSessionInvalid):
				return User{}, ErrUnauthenticated
			case err != nil:
				return User{}, err // 500, con il log
			}
			return userFromLimen(c, s)
		}),
	}
}

func userFromLimen(ctx context.Context, s *limen.ValidatedSession) (User, error) {
	m, err := activeMember(ctx, s) // org attiva e ruolo, dal plugin organization di Limen
	if err != nil {
		return User{}, err
	}
	return User{ID: fmt.Sprint(s.User.ID), Email: s.User.Email, Org: m.OrgID, Role: m.Role}, nil
}

// hasCredentials dice se la richiesta porta un cookie di sessione o un header Authorization.
func hasCredentials(r *http.Request) bool {
	if r.Header.Get("Authorization") != "" {
		return true
	}
	_, err := r.Cookie("ssid")
	return err == nil
}
```

### todos.go

```go
package main

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/gowuwu/gowuwu/app"
	"github.com/gowuwu/gowuwu/authz"
	"github.com/gowuwu/gowuwu/opt"
	"github.com/gowuwu/gowuwu/problem"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Todo struct {
	ID      string     `json:"id"`
	Org     string     `json:"-"`
	Owner   string     `json:"owner"`
	Title   string     `json:"title"`
	Done    bool       `json:"done"`
	Locked  bool       `json:"locked"`
	Due     *time.Time `json:"due,omitempty"`
	Version int        `json:"version"`
}

// TodoView è quello che esce: il todo, più cosa può farci chi chiama.
type TodoView struct {
	Todo
	Can authz.Can[*Todo] `json:"can"`
}

var (
	ErrNotFound    = problem.New(http.StatusNotFound, "TODO_NOT_FOUND", "Todo not found")
	ErrChanged     = problem.New(http.StatusPreconditionFailed, "TODO_CHANGED", "Todo has a newer version")
	ErrNotTheOwner = problem.New(http.StatusForbidden, "TODO_NOT_THE_OWNER", "This todo is not yours")
	ErrLocked      = problem.New(http.StatusConflict, "TODO_LOCKED", "This todo is locked")
)

// Permessi delle op: nomi stabili, come i codici dei problem.
var (
	TodosRead  = authz.Perm("todos:read")
	TodosWrite = authz.Perm("todos:write")
)

var roles = authz.Roles{
	"viewer": {TodosRead},
	"member": {TodosRead, TodosWrite},
	"admin":  {TodosRead, TodosWrite},
}

// Regole sulla riga.
func isOwner(u User, t *Todo) bool      { return t.Owner == u.ID }
func isUnlocked(_ User, t *Todo) bool   { return !t.Locked }
func ownerOrAdmin(u User, t *Todo) bool { return t.Owner == u.ID || u.Role == "admin" }

var (
	canUpdate = authz.Rule("update", authz.Require(isOwner, ErrNotTheOwner), authz.Require(isUnlocked, ErrLocked))
	canDelete = authz.Rule("delete", authz.Require(ownerOrAdmin, ErrNotTheOwner))
	todoCan   = authz.Set(canUpdate, canDelete) // le chiavi di "can"
)

// visible è il filtro della lista: un admin vede tutta l'org, gli altri i propri.
func visible(u User) Filter {
	if u.Role == "admin" {
		return Filter{Org: u.Org}
	}
	return Filter{Org: u.Org, Owner: u.ID}
}

// Input: ogni campo dice da dove arriva. Senza tag: lo fornisce un plugin.

type ListTodos struct {
	User  User
	Limit int   `query:"limit" validate:"min=1,max=100" default:"20"`
	Done  *bool `query:"done"`
}

type GetTodo struct {
	User User
	ID   string `path:"id"`
}

type CreateTodo struct {
	User  User
	Title string     `json:"title" validate:"required,max=200"`
	Due   *time.Time `json:"due"`
}

type UpdateTodo struct {
	User    User
	ID      string                  `path:"id"`
	Version int                     `header:"If-Match" validate:"required"`
	Title   *string                 `json:"title" validate:"omitempty,min=1,max=200"`
	Due     opt.Nullable[time.Time] `json:"due"`
}

type DeleteTodo struct {
	User User
	ID   string `path:"id"`
}

type Reminded struct {
	Sent int `json:"sent"`
}

// Mailer è quello che serve a Todos per mandare mail: SMTP in produzione, uno finto nei test.
type Mailer interface {
	Send(ctx context.Context, to, subject string) error
}

// Todos ha i comandi. Le dipendenze arrivano da NewTodos.
type Todos struct {
	pool  *pgxpool.Pool
	mail  Mailer
	store *Store // il SQL di store.go: ogni metodo riceve il pool o una transazione
}

func NewTodos(pool *pgxpool.Pool, mailer Mailer) *Todos {
	return &Todos{pool: pool, mail: mailer, store: NewStore()}
}

func (t *Todos) List(c *app.Ctx[ListTodos]) ([]TodoView, error) {
	u := c.Input.User
	rows, err := t.store.List(c, t.pool, visible(u), c.Input.Done, c.Input.Limit) // una query, già filtrata
	if err != nil {
		return nil, err
	}
	out := make([]TodoView, len(rows))
	for i := range rows {
		out[i] = view(u, &rows[i])
	}
	return out, nil
}

func (t *Todos) Get(c *app.Ctx[GetTodo]) (TodoView, error) {
	todo, err := t.find(c, t.pool, c.Input.User, c.Input.ID)
	if err != nil {
		return TodoView{}, err
	}
	return view(c.Input.User, todo), nil
}

func (t *Todos) Create(c *app.Ctx[CreateTodo]) (TodoView, error) {
	in := c.Input
	todo := &Todo{Org: in.User.Org, Owner: in.User.ID, Title: in.Title, Due: in.Due, Version: 1}
	if err := t.store.Insert(c, t.pool, todo); err != nil {
		return TodoView{}, err
	}
	c.Log().Info("todo created", "id", todo.ID, "org", todo.Org)
	return view(in.User, todo), nil // 201
}

func (t *Todos) Update(c *app.Ctx[UpdateTodo]) (TodoView, error) {
	in := c.Input
	var out TodoView
	// commit se la funzione restituisce nil, rollback altrimenti
	err := pgx.BeginFunc(c, t.pool, func(tx pgx.Tx) error {
		todo, err := t.find(c, tx, in.User, in.ID)
		if err != nil {
			return err
		}
		if err := canUpdate.Check(in.User, todo); err != nil {
			return err // 403 TODO_NOT_THE_OWNER o 409 TODO_LOCKED
		}
		if in.Title != nil {
			todo.Title = *in.Title
		}
		switch {
		case in.Due.IsUndefined(): // non inviata: resta
		case in.Due.IsNull(): // null: tolta
			todo.Due = nil
		default:
			due, _ := in.Due.Get()
			todo.Due = &due
		}
		changed, err := t.store.Update(c, tx, todo, in.Version) // WHERE version = If-Match
		if err != nil {
			return err
		}
		if !changed {
			return ErrChanged.Detail("If-Match is %d, but the todo changed", in.Version)
		}
		todo.Version = in.Version + 1 // la versione nuova, scritta dall'UPDATE
		out = view(in.User, todo)
		return nil
	})
	return out, err
}

func (t *Todos) Delete(c *app.Ctx[DeleteTodo]) error {
	in := c.Input
	todo, err := t.find(c, t.pool, in.User, in.ID)
	if err != nil {
		return err
	}
	if err := canDelete.Check(in.User, todo); err != nil {
		return err
	}
	return t.store.Delete(c, t.pool, todo.Org, todo.ID) // nil: 204
}

// Remind gira col cron: nessun chiamante, nessun User.
func (t *Todos) Remind(c *app.Ctx[app.NoInput]) (Reminded, error) {
	due, err := t.store.DueToday(c, t.pool)
	if err != nil {
		return Reminded{}, err
	}
	for _, d := range due {
		if err := t.mail.Send(c, d.Email, "Due today: "+d.Title); err != nil {
			return Reminded{}, err
		}
	}
	return Reminded{Sent: len(due)}, nil
}

// find carica un todo visibile a chi chiama. Un'altra org o un todo non visibile: 404, mai 403.
// DBTX è l'interfaccia di sqlc: va bene il pool o una transazione.
func (t *Todos) find(ctx context.Context, db DBTX, u User, id string) (*Todo, error) {
	todo, err := t.store.Get(ctx, db, visible(u), id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound.Detail("no todo with id %q", id)
	}
	return todo, err
}

func view(u User, t *Todo) TodoView {
	return TodoView{Todo: *t, Can: todoCan.Verdicts(u, t)}
}
```

### Cosa esce

| Op | HTTP | CLI | MCP | Cron |
| --- | --- | --- | --- | --- |
| `status` | `GET /status`, anche senza token |  |  |  |
| `me` | `GET /me` | `todoapp me` | `me` |  |
| `todos.list` | `GET /todos?limit=10` | `todoapp todos list --limit 10` | `todos.list` |  |
| `todos.get` | `GET /todos/1` | `todoapp todos get 1` | `todos.get` |  |
| `todos.create` | `POST /todos`, 201 | `todoapp todos create --title "Buy milk"` | `todos.create` |  |
| `todos.update` | `PATCH /todos/1` con `If-Match` | `todoapp todos update 1 --if-match 1 --null due` | `todos.update` |  |
| `todos.delete` | `DELETE /todos/1`, 204 | `todoapp todos delete 1` |  |  |
| `webhooks.stripe` | `POST /webhooks/stripe` |  |  |  |
| `jobs.remind` |  |  |  | ogni giorno alle 8 |
| rotte di Limen | `/auth/*`, senza sessione |  |  |  |
| documentazione (openapi) | `/docs`, `/openapi.json`, senza sessione |  |  |  |
| sonde e metriche (observability) | `:9090/livez`, `/readyz`, `/healthz`, `/metrics` |  |  |  |

MCP via HTTP risponde su `/mcp`, con il bearer token dell'utente. CLI e MCP stdio (`todoapp mcp`) mandano il token della variabile `TODO_TOKEN`.
