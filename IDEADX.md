# gowuwu

**gowuwu prende dei comandi e li collega a uno o più canali:** HTTP, CLI, MCP e cron.

Un comando si scrive una volta sola, come un normale metodo Go con un input e un output. Regole, validazione ed errori valgono su tutti i canali e anche quando lo si chiama dal codice.

- Le sezioni 1-8 descrivono il design. La 9 dice cosa è stato provato nel prototipo, in [`prototypes/v0.2/`](prototypes/v0.2/).
- **Le domande aperte sono tutte nella sezione 10.** La più importante è come dichiarare gli errori di un comando. Fino ad allora, gli esempi usano un normale `error`. Il prototipo usa invece la sintassi alternativa della sezione 10, quindi le sue firme sono diverse.

## 1. Un esempio completo

`app/app.go` dice quali canali ed estensioni usa l'app:

```go
package app

type App struct {
	gowuwu.Core[App]
	web.Routes[App]      // HTTP
	cli.CommandLine[App] // CLI
	auth.Auth[App]       // aggiunge .SignedIn() e MustUser()
}

type Ctx[In any] = gowuwu.AppCtx[App, In]
```

`todos/todos.go` contiene l'interfaccia e quello che usano più comandi:

```go
package todos

type TodoCommands interface {
	Create(c *app.Ctx[NewTodo]) (Created, error)
	Get(c *app.Ctx[TodoID]) (Todo, error)
}

type Service struct{ db *DB }

func New(db *DB) TodoCommands { return &Service{db} }

type Todo struct {
	ID    int
	Title string
	By    string
}

type TodoID struct {
	ID int `validate:"required"`
}

func (s *Service) Get(c *app.Ctx[TodoID]) (Todo, error) {
	return s.db.Get(c, c.In.ID)
}
```

`todos/create.go` contiene tutto quello che serve a `Create`:

```go
package todos

type NewTodo struct {
	Title string `validate:"required,max=100"`
}

type Created struct {
	Status   int    `http:"status=201"`
	Location string `http:"header=Location"`
	Todo     `result:"*"`
}

func (s *Service) Create(c *app.Ctx[NewTodo]) (Created, error) {
	todo, err := s.db.Insert(c, c.In.Title, c.Ext().MustUser().Name)
	return Created{Location: fmt.Sprintf("/todos/%d", todo.ID), Todo: todo}, err
}
```

`main.go` collega tutto:

```go
a := gowuwu.NewApp[app.App](
	web.Config{Addr: ":8080"},
	auth.Config{FindUser: db.FindUser},
)
todo := todos.New(db)

t := a.Branch().Path("/todos")
t.Add(todo.Create).Post("").SignedIn().CLI()
t.Add(todo.Get).Get("/{id}").CLI()

a.Run()
```

Lo stesso comando funziona su HTTP, sulla CLI e dal codice:

```console
$ curl localhost:8080/todos -H 'Authorization: ada' -H 'Content-Type: application/json' -d '{"title":"Milk"}'
{"id":1,"title":"Milk","by":"ada"}

$ todoapp todo create Milk --authorization ada
{
	"id": 1,
	"title": "Milk",
	"by": "ada"
}
```

```go
created, err := a.Call(ctx, todos.TodoCommands.Create, todos.NewTodo{Title: "Milk"})
```

## 2. I comandi

### Aggiungere un comando

```go
todo := todos.New(db) // todos.TodoCommands
a.Add(todo.Create).Post("/todos").CLI()
```

- `New` restituisce l'interfaccia. Se manca un metodo o una firma è sbagliata, **non compila**.
- `Add` registra un comando, ma non lo espone. Lo fanno `.Post`, `.CLI` e gli altri canali.
- **`todo` deve avere come tipo un'interfaccia con un nome che finisce in `Commands`.** Con un `*Service` o una normale struct, l'app non parte.
- Il nome pubblico viene dall'interfaccia, senza `Commands`, e dal metodo: `TodoCommands.Create` diventa `todo.create`. Si cambia con `.Name("...")`, per esempio per tenerlo uguale quando si rinomina il metodo.

Le interfacce hanno qualche limite:

- Anche un comando piccolo ha bisogno di un'interfaccia, e la sua firma si scrive due volte: lì e nell'implementazione.
- Le interfacce generiche bloccano l'avvio.
- Se `BothCommands` incorpora `OneCommands`, `BothCommands.Run` e `OneCommands.Run` sono comandi diversi.
- Per riconoscere un comando, il framework usa il nome che Go dà alla funzione. Non può capire se quel nome è di un'interfaccia o di una struct che finisce in `Commands`. Go non garantisce nemmeno che il formato resti uguale, quindi i test vanno lanciati a ogni sua nuova versione.

### Chiamare un comando

```go
created, err := a.Call(ctx, todos.TodoCommands.Create, todos.NewTodo{Title: "Milk"})
// created.Title, created.Location
```

- Input e output sono tipizzati. Con un input sbagliato non compila.
- `Call` applica regole e validazione, e restituisce l'errore originale. Chiamare direttamente `todo.Create` le salta.
- Chi chiama importa `todos`, ma non ha bisogno di un'istanza. `todos` importa `app` e non il contrario, quindi qui non c'è un import ciclico. Come sempre in Go, due package come `todos` e `users` non possono importarsi a vicenda.
- **Un comando non può chiamarne un altro.** Il codice in comune va in una normale funzione Go.

### Collegare un comando aggiunto da un'estensione

`Command` ritrova un comando già aggiunto, così lo puoi collegare ai canali:

```go
a.Command(auth.SessionCommands.SignIn).Post("/session").CLI()
```

Se non è stato aggiunto, l'app non parte.

### Trovare i comandi dimenticati

Un comando senza `Add` non è esposto, e `Call` restituisce un errore. L'app però parte, perché da `todo.Create` il framework non può sapere quali altri metodi ci sono. Lo controlla un test:

```go
func TestCommands(t *testing.T) {
	gowuwu.CheckAll[todos.TodoCommands](t, newApp()) // la stessa app di main
}
```

Serve una riga per ogni interfaccia. Se ne dimentichi una, `CheckAll` non la controlla.

### Cambiare implementazione

Nei test si passa un'implementazione finta al posto di `todos.New(db)`. Si può anche cambiare un solo comando, per esempio per aggiungere una cache. Gli altri usano quello originale:

```go
type cached struct{ todos.TodoCommands }

func (t cached) Get(c *app.Ctx[todos.TodoID]) (todos.Todo, error) {
	// cache, poi t.TodoCommands.Get(c)
}

var todo todos.TodoCommands = cached{todos.New(db)} // il tipo è l'interfaccia
```

Si possono anche usare due valori della stessa interfaccia in due rami. Uno dei due comandi cambia nome con `.Name("...")`, e `Call` si chiama dal ramo giusto.

### Organizzare i file

**Il framework non impone niente su package e file.** Il consiglio è un package per dominio, con un file per comando:

```txt
app/app.go         App e Ctx
todos/
  todos.go         interfaccia, Service, New e quello che usano più comandi
  create.go        input, output, errori e codice di Create
  create_test.go   i suoi test
  db.go            le query, se non stanno in un altro package
main.go            collega tutto
```

- Per cambiare un comando basta aprire il suo file, più l'interfaccia se cambia la firma.
- I comandi più piccoli, come `Get`, possono restare in `todos.go`.
- È meglio non dividere per tipo, con un file per gli input e uno per gli errori.

## 3. Input e output

### Da dove arriva l'input

Su HTTP:

| Campo | Da dove arriva |
| --- | --- |
| con un tag `http` | da dove dice il tag |
| senza tag `http`, con lo stesso nome di un `{parametro}` del path | path |
| gli altri, con GET e DELETE | query |
| gli altri, con POST, PUT e PATCH | body, JSON o form |

Sulla CLI i campi diventano opzioni o argomenti: `todo get --id 1` e `todo get 1` sono uguali. Su MCP diventano parametri del tool. Cron non passa un input, quindi un campo obbligatorio blocca l'avvio.

### I tag

**Il tag di un canale inizia con il suo nome.** Quelli che valgono per tutti, come `validate` e `result`, non hanno un prefisso:

```go
type Search struct {
	Page  int    `http:"query=page"`                      // su CLI e MCP è un normale valore
	Trace string `http:"header=X-Trace" cli:"flag=trace"` // su MCP è un normale valore
}
```

| Tag | Input | Output | Errore con dati |
| --- | --- | --- | --- |
| `http` | `path`, `query`, `header`, `cookie`, `body` | `header`, `status` | `header` |
| `cli` | `flag` | | |
| `mcp` | `header` | | |

- Ogni canale legge solo il suo tag. **Nelle regole, `header`, `cookie` e `flag` sono più protetti** (sezione 6).
- Ogni tag contiene una cosa sola. Un valore predefinito per un header dell'output va in un tag a parte, come `default:"text/csv"`.
- `header`, `cookie` e `flag` hanno sempre un nome. Con `path` e `query` è facoltativo: `http:"query"` usa quello del campo. `http:"body"` non ha un nome: per cambiarlo si usa il tag `json`.
- `cli:"flag=..."` cambia il nome dell'opzione. `mcp:"header=..."` legge un header della richiesta HTTP, e il modello non vede quel campo. Con MCP via stdio resta vuoto.

**Il core controlla i tag all'avvio, anche quelli dei canali che l'app non usa:**

- `http:"qurey=page"` blocca l'avvio, perché `qurey` non esiste.
- `header:"Location"` blocca l'avvio, perché manca il canale. L'errore dice di scrivere `http:"header=Location"`. Vale anche per `path`, `query`, `cookie`, `status`, `body` e `flag`. Nella sintassi alternativa degli errori, `status:"402"` accanto a `gowuwu.Fail` è invece corretto.
- I tag delle altre librerie non cambiano niente per i canali, anche se contengono un `=`, come `jsonschema:"title=Todo"`.

**Se però sbagli il nome del canale**, come in `htpp:"header=X-Token"`, sembra il tag di un'altra libreria:

- **In un input o in una regola**, il campo diventa un normale valore. In una regola resta protetto solo se un altro suo tag ha `header`, `cookie` o `flag`. I campi usati per la sicurezza vanno quindi provati in un test.
- **In un output**, l'app non parte se un altro campo ha un tag `http` o `result` valido. Altrimenti il valore finisce nel risultato.

### Preparare e controllare l'input

```go
func (in *NewTodo) InTransform(ctx context.Context) error {
	in.Title = strings.TrimSpace(in.Title)
	return nil
}
```

- `InTransform` è facoltativo e prepara i dati.
- Poi si controllano i tag `validate`, quelli di `go-playground/validator`.
- Alla fine gira `Validate`, anche lui facoltativo, per i controlli che riguardano più campi.

Se l'input non è valido, l'errore elenca i campi sbagliati.

### L'output

**Senza tag, tutto l'output è il risultato.** Se servono anche status, header o cookie, si indicano con i tag, e `result:"*"` dice qual è il risultato:

```go
type Saved struct {
	Status int `http:"status=200,201"` // il comando sceglie. Zero vuol dire il primo
	Todo   `result:"*"`
}

type Page struct {
	Link  string `http:"header=Link"`
	Todos []Todo `result:"*"` // [...]
}

type CSV struct {
	Type string `http:"header=Content-Type" default:"text/csv"`
	Data []byte `result:"*"`
}

type LoggedOut struct { // nessun risultato: 204
	Session http.Cookie `http:"header=Set-Cookie"`
}
```

**O nessun campo ha un tag `http` o `result`, o ce l'hanno tutti.** Se solo alcuni campi hanno uno di questi tag, l'app non parte. Così un token dimenticato accanto a `result:"*"` non finisce nella risposta. I campi privati e quelli con `json:"-"` non contano, perché non escono mai.

- `result:"*"` va su un solo campo, con qualsiasi nome. Su un tipo incorporato basta un tag anche se ha 20 campi, e si scrive ancora `created.Title`.
- **Se dimentichi tutti i tag, il framework non può accorgersene:** `struct{ Token string; Todo }` va tutta nella risposta.
- Il tipo con `result:"*"` non può contenere altri tag `http` per la risposta o `result`. Verrebbero ignorati, e un token da mandare in un header finirebbe nel risultato.
- Un tipo con un JSON tutto suo, come `time.Time`, non si può incorporare in un output con dei tag. Serve un campo con un nome.
- Anche un cookie senza tag blocca l'avvio.
- Se il comando usa uno status che non è nel tag, la risposta è un 500, anche in sviluppo. A quel punto il comando è già stato eseguito, quindi l'errore va trovato nei test.

**Ogni canale riceve solo il risultato**, a meno che non chieda anche il resto, come fa HTTP. Così la CLI non mostra per sbaglio il cookie del login.

### Un metodo per canale

Se i tag non bastano, input e output possono avere un metodo per canale. Per esempio, la CLI può chiedere una conferma:

```go
type DeleteTodo struct {
	ID int `validate:"required"`
}

func (in *DeleteTodo) CLI(a *cli.Args) error {
	a.Confirm("Delete todo %d?", in.ID)
	return nil
}
```

```console
$ todoapp todo delete 7
Delete todo 7? [y/N] y
$ todoapp todo delete 8 --yes
```

`Confirm` prepara la domanda, e la CLI la fa solo se l'input è valido. Se serve una conferma anche su MCP, si usa `r.Confirm(...)` in `MCP(r *mcp.Request) error`. Se più comandi usano lo stesso input, il metodo vale per tutti.

| Canale | Input | Output |
| --- | --- | --- |
| HTTP | `HTTP(*web.Request) error` | `HTTP(*web.Response) error` |
| CLI | `CLI(*cli.Args) error` | `CLI(*cli.Output) error` |
| MCP | `MCP(*mcp.Request) error` | `MCP(*mcp.Result) error` |

1. **I tag dichiarano, il metodo riempie.** Il metodo può usare solo gli status e gli header scritti nei tag, così OpenAPI resta corretta.
2. **Il metodo aggiunge, non sostituisce.** Prima si applicano i tag dell'output, poi si chiama il metodo. Se non scrive il risultato, lo scrive il framework. Gli errori del comando non passano da qui. Un errore del metodo sull'output diventa un 500.
3. **Il metodo sull'input prepara solo i dati.** I controlli di sicurezza, come la firma di un webhook, vanno in una regola o nel comando. Altrimenti gli altri canali e `Call` li saltano.

### L'ordine di una chiamata

1. le regole, dall'esterno all'interno. Ognuna legge il suo input quando tocca a lei;
2. lettura dell'input del comando;
3. metodo del canale sull'input, come `CLI()`;
4. `InTransform`;
5. i tag `validate`;
6. `Validate`;
7. conferma;
8. comando;
9. `Release` delle risorse. Se il commit fallisce, il client riceve un errore;
10. scrittura dell'output.

`Call` salta i passaggi del canale. Il codice di una regola dopo `next` gira dopo il comando.

## 4. Errori

```go
var (
	ErrTodoNotFound    = gowuwu.NotFound("todo_not_found", "todo not found")
	ErrAlreadyArchived = gowuwu.Conflict("already_archived", "already archived")
	ErrNoCredit        = gowuwu.NewError(402, "no_credit", "no credit left")
)
```

- Un errore ha **status, codice e messaggio**. Il codice è per i client, il messaggio per le persone.
- `NotFound(code, message)` è solo uno shortcut di `NewError(404, code, message)`. Lo stesso vale per `Invalid` (400), `Unauthenticated` (401), `Forbidden` (403), `Conflict` (409), `Limited` (429), `Unavailable` (503) e `Timeout` (504).
- **Lo status sta nel core**, perché non riguarda solo HTTP. Gli altri canali lo traducono a modo loro, per esempio in un exit code sulla CLI o in un errore del tool su MCP.
- Il codice si scrive a mano, perché Go non può leggere il nome di una variabile mentre il programma gira.

Un errore con dei dati è una struct, e `Unwrap` dice quale errore è. I campi con `http:"header=..."` diventano header, gli altri vanno nella risposta. Qui `result` non serve:

```go
var ErrTooManyTodos = gowuwu.Limited("too_many_todos", "too many todos")

type TooManyTodos struct {
	RetryAfter int `http:"header=Retry-After"`
	Max        int
}

func (TooManyTodos) Error() string { return ErrTooManyTodos.Error() }
func (TooManyTodos) Unwrap() error { return ErrTooManyTodos }
```

Su HTTP un errore è `application/problem+json`:

```json
{"title": "Conflict", "status": 409, "code": "already_archived", "detail": "already archived"}
```

**I canali mostrano solo gli errori dichiarati** dal comando o dalle sue regole e quelli del framework, come l'input non valido. Con qualsiasi altro errore, il client riceve un 500 generico e il log dice cosa è successo. Come dichiarare quelli di un comando è la prima domanda della sezione 10.

In OpenAPI, ogni comando e status ha un enum con i soli codici possibili:

```yaml
code: {type: string, enum: [already_archived, todo_locked]}
```

`openapi-typescript` lo trasforma in una union:

```ts
code: "already_archived" | "todo_locked";
```

Se uno status ha errori con e senza dati, lo schema è un `oneOf`.

## 5. App e rami

`App` è la struct dell'utente. Contiene `gowuwu.Core[App]` e solo i canali e le estensioni che servono. Se basta il core, c'è già `gowuwu.App`, che non ha **nessun canale, nemmeno HTTP**.

`Branch()` crea **un ramo della stessa app**:

```go
a := gowuwu.NewApp[app.App](...)
a.Use(ops.Log) // vale per tutta l'app
user := users.New(db)

admin := a.Branch().Path("/admin").SignedIn() // vale solo qui sotto
admin.Add(user.Ban).Post("/ban")
```

**Quello che metti in un punto vale lì e per tutto quello che sta sotto**, non per chi sta sopra o accanto.

Un ramo ha gli stessi metodi dell'app perché in Go è dello stesso tipo. Però non si avvia e non ha una configurazione sua. `Run`, `Exec`, `Handler` e `Spec` su un ramo danno quindi un errore.

La configurazione si passa a `NewApp`. Se ne passi una che nessuno usa, l'app non parte.

## 6. Regole

Una regola è codice che gira intorno ai comandi, su ogni canale e con `Call`:

```go
func logCall(c *gowuwu.Ctx[gowuwu.NoInput], next gowuwu.Next) error {
	start := time.Now()
	err := next(c)
	slog.Info("call", "command", c.CommandName(), "channel", c.Channel(), "took", time.Since(start), "err", err)
	return err
}

a.Wrap(logCall)
```

- `Wrap` si può usare su tutta l'app, su un ramo o su un solo comando: `a.Add(todo.Create).Wrap(logCall)`.
- Dopo la regola si scrivono i suoi errori, come in `a.Wrap(member, ErrNotAMember)`. Finiscono da soli in OpenAPI.
- `c.Channel()` si confronta con `gowuwu.HTTP`, `gowuwu.CLI`, `gowuwu.MCP` o `gowuwu.Cron`. Per una chiamata dal codice, nessuna di queste costanti è uguale.
- Per usare i metodi delle estensioni, una regola riceve `*app.Ctx[In]` e chiama `c.Ext()`.

### Le regole hanno un input, come i comandi

Usano **gli stessi tag, lo stesso `InTransform`, la stessa validazione e gli stessi metodi per canale**:

```go
type Org struct {
	OrgID int `http:"path=orgID" validate:"required"`
}

func member(c *app.Ctx[Org], next gowuwu.Next) error {
	if !isMember(c, c.In.OrgID, c.Ext().MustUser()) {
		return ErrNotAMember
	}
	return next(c)
}

org := orgs.New(db)
o := a.Branch().Path("/orgs/{orgID}").SignedIn().Wrap(member, ErrNotAMember)
o.Add(org.Members).Get("/members") // Members non ha bisogno di OrgID
```

L'input di una regola finisce **da solo** in OpenAPI, nelle opzioni della CLI e nei parametri di MCP. I campi con `header`, `cookie` o `flag` non sono però parametri di MCP, e appaiono in OpenAPI o nella CLI solo se hanno il tag di quel canale. In OpenAPI, `Authorization` diventa un `securityScheme`, perché come normale header verrebbe ignorato.

### Header, cookie e opzioni sono protetti

```go
type Credentials struct {
	Token string `http:"header=Authorization" cli:"flag=authorization" mcp:"header=Authorization"`
}
```

**Se un campo di una regola ha `header`, `cookie` o `flag` in almeno un tag, non arriva mai dal normale input del comando**, su nessun canale. Ogni canale legge solo il suo tag. Se non c'è, il campo resta vuoto:

| | Campi con `header`, `cookie` o `flag` | Altri campi |
| --- | --- | --- |
| HTTP | l'header o il cookie del tag `http` | path, query o body, come nei comandi |
| CLI | l'opzione del tag `cli`, come `--authorization ada` | un'opzione o un argomento |
| MCP | l'header del tag `mcp`. Via stdio sono vuoti | un parametro del tool |
| cron | vuoti | vuoti |
| `Call` | `gowuwu.WithInput(ctx, auth.Credentials{Token: "ada"})` | il valore del comando, se ha lo stesso campo. Altrimenti `WithInput` |

In un handler aggiunto con `Handle`, se non si usa `WithInput`, una `Call` che riceve `r.Context()` legge questi campi dalla richiesta, con il tag `http`.

- **Un token nel body, nel messaggio di una coda o scelto dal modello non vale come login.** Se manca il tag di un canale, lì il login con il token non funziona, ma non si può falsificare.
- Un campo protetto non può avere anche `path`, `query` o `body` nel tag di un altro canale: l'app non parte.
- **Se una regola e un comando hanno lo stesso campo non protetto, partono dallo stesso valore**, anche con `WithInput`. La regola non può controllare `OrgID: 1` mentre il comando usa `OrgID: 2`. Se il tipo o la sorgente sono diversi, l'app non parte. `InTransform` può però cambiare uno dei due valori: non va usato sui campi che decidono i permessi.
- **Una regola gira prima che si legga l'input del comando.** Se `.SignedIn()` è la prima regola che può bloccare la chiamata, senza login un JSON sbagliato dà 401, non 400. Per questo `Token` non ha `validate:"required"`: darebbe 400.
- Una regola sopra un `Handle` può usare solo header e cookie, perché un handler non ha un input. Se le serve altro, l'app non parte.
- `--authorization` può restare nella cronologia del terminale. Il metodo `CLI()` della regola può leggere il token da un file o da una variabile d'ambiente. Nel prototipo `auth` non lo fa.

### Scegliere i comandi prima dell'avvio

Un'estensione può scegliere i comandi dentro `Each` e aggiungere una regola con `cmd.Wrap`. **La regola è la stessa che si passa ad `a.Wrap`:**

```go
a.Each(func(cmd *gowuwu.Command) error {
	if cmd.Exposed(gowuwu.MCP) {
		cmd.Wrap(needsReason, ErrNeedsReason)
	}
	return nil
})
```

In OpenAPI, il suo input e i suoi errori sono solo sui comandi scelti. Con `a.Wrap` e un `if` sarebbero su tutti.

- **`Exposed` sceglie il comando, non la chiamata.** Se un comando è su MCP e HTTP, la regola vale su entrambi. Per bloccare solo le chiamate da MCP, deve controllare anche `c.Channel() == gowuwu.MCP`. Il suo input viene però validato su tutti i canali.
- **L'ordine delle estensioni non cambia il risultato di `Exposed`.** Il canale si registra appena si chiama `.MCP()`, `.CLI()` o `.Get()`. Vale anche con `Command` e `Handle`.
- `Exposed` dice solo sì o no, perché un altro `Each` può ancora cambiare il nome del comando. **Percorsi, opzioni, parametri e OpenAPI si calcolano dopo tutti gli `Each`.** Così anche queste regole possono leggere path e query.
- `cmd.Exposed("mcp")` e `gowuwu.MPC` **non compilano**.
- La regola gira dove si trova l'`Each`. Se è su tutta l'app, gira prima di un `.SignedIn()` messo su un ramo o su un comando.

## 7. Estensioni

**Un'estensione è una funzione che riceve l'app o un ramo. Può fare tutto quello che fai tu, ma non può creare canali.** Se le basta il core, riceve `*gowuwu.App` e non dipende da nessun canale:

```go
func Log(a *gowuwu.App) { a.Wrap(logCall) } // la regola della sezione 6

func Monitor(db *DB) func(*gowuwu.App) {
	return func(a *gowuwu.App) {
		a.Use(Log) // un'altra estensione
		a.Init(func(ctx context.Context) (func(context.Context) error, error) {
			return db.Close, db.Open(ctx) // apre, e alla fine chiude
		})
		a.Start(db.CleanUp) // gira insieme all'app
	}
}

a.Use(Monitor(db))
a.Add(user.Ban).Use(Log) // solo su un comando
```

| Per | Si usa |
| --- | --- |
| aggiungere comandi | `Add` |
| collegare un comando già aggiunto | `Command` |
| creare un ramo | `Branch` |
| usare altre estensioni | `Use` |
| aggiungere una regola | `Wrap` |
| vedere o modificare ogni comando prima dell'avvio | `Each` |
| fare un controllo finale prima dell'avvio | `Ready` |
| aprire una risorsa e chiuderla alla fine | `Init` |
| far girare qualcosa insieme all'app | `Start` |
| gestire gli argomenti del programma | `Main` |
| leggere la configurazione | `Config[Config]()` |
| bloccare l'avvio con un errore | `Fail` |
| salvare un'impostazione e rileggerla | `Set` e `Find` |

Anche la propria app si divide così:

```go
func addTodos(todo todos.TodoCommands) func(*app.App) {
	return func(a *app.App) {
		a.Add(todo.Create).Post("/todos").SignedIn().CLI()
		a.Add(todo.Get).Get("/todos/{id}").CLI()
	}
}

a.Use(addTodos(todos.New(db)))
```

### Quando un'estensione ha bisogno di un'altra

Dichiara quello che le serve in una struct chiamata `Needs`. Per esempio, a `health` serve HTTP:

```go
package health

type Needs struct {
	gowuwu.Core[Needs]
	web.Routes[Needs]
}

func Check(a *Needs) {
	a.Handle("GET /health", handler)
}
```

Si usa con `a.Use(health.Check)`. Se nell'`App` manca `web.Routes`, l'app non parte e l'errore dice cosa aggiungere. Così un'estensione non attiva HTTP di nascosto.

Se HTTP serve solo a una parte dell'estensione, quella parte va in una funzione separata, con la sua `Needs`. La usa solo chi la vuole.

### Aggiungere metodi

Per aggiungere un metodo alla catena, come `.SignedIn()`, o a `c.Ext()`, come `MustUser()`, serve una struct che contiene `gowuwu.Ext[S]`. L'utente la mette nella sua `App`.

Se la struct ha anche un metodo `Setup`, **parte da solo** e può fare tutto quello che fa un'estensione. Per esempio, `auth` aggiunge i metodi e i comandi per il login. **Non importa nessun canale**, perché i tag sono solo testo:

```go
package auth

type User struct{ Name string }

type Config struct {
	FindUser func(ctx context.Context, token string) (User, error)
	Login    func(ctx context.Context, name, password string) (token string, err error)
}

type Credentials struct {
	Token string `http:"header=Authorization" cli:"flag=authorization" mcp:"header=Authorization"`
}

var ErrSignIn = gowuwu.Unauthenticated("sign_in_first", "sign in first")

type Auth[S any] struct{ gowuwu.Ext[S] }

// Nella catena: .SignedIn()
func (a *Auth[S]) SignedIn() *S {
	return a.Wrap(func(c *gowuwu.Ctx[Credentials], next gowuwu.Next) error {
		if _, err := user.Get(c); err == nil {
			return next(c) // l'utente c'è già, per esempio grazie a WithUser
		}
		if c.In.Token == "" {
			return ErrSignIn
		}
		u, err := c.Config[Config]().FindUser(c, c.In.Token)
		if err != nil {
			return err
		}
		return next(user.With(c, u))
	}, ErrSignIn)
}

// Nei comandi: c.Ext().MustUser()
func (a Auth[S]) MustUser() User { return user.Must(a.Ctx()) }

// Per chi ha già verificato l'utente, come un bot, e per i test
func WithUser(ctx context.Context, u User) context.Context { return user.With(ctx, u) }

// Lo impostano SignedIn e WithUser
var user = gowuwu.NewValue(func(*gowuwu.Call) (User, error) { return User{}, ErrSignIn })

func (*Auth[S]) Setup(a *gowuwu.App) {
	cfg := a.Config[Config]()
	if cfg.FindUser == nil {
		a.Fail("needs auth.Config{FindUser: ...}")
	}
	if cfg.Login != nil {
		a.Use(commands) // senza Login, niente comandi
	}
}

type Needs struct {
	gowuwu.Core[Needs]
	Auth[Needs]
}

type Ctx[In any] = gowuwu.AppCtx[Needs, In]

type SessionCommands interface {
	SignIn(c *Ctx[Login]) (Token, error)
	Me(c *Ctx[gowuwu.NoInput]) (User, error)
}

func commands(a *Needs) {
	var s SessionCommands = session{a.Config[Config]()}
	a.Add(s.SignIn)
	a.Add(s.Me).SignedIn()
}
```

Il codice completo, con la sintassi alternativa degli errori, è in [`prototypes/v0.2/example/auth/auth.go`](prototypes/v0.2/example/auth/auth.go).

**L'estensione aggiunge comandi e regole, ma i canali li sceglie chi la usa:**

```go
a.Command(auth.SessionCommands.SignIn).Post("/session").CLI() // HTTP e CLI
a.Command(auth.SessionCommands.Me).CLI()                      // solo CLI
```

Senza un canale, questi comandi si possono comunque chiamare con `Call`.

**`MustUser()` funziona solo se prima c'è `.SignedIn()` o `WithUser`.** Altrimenti il comando fallisce: non può usare un utente vuoto. Il framework non può controllarlo all'avvio, quindi serve un test.

### L'ordine di avvio

1. `NewApp` chiama i `Setup` delle estensioni in `App`. Poi il codice aggiunge comandi, regole e altre estensioni.
2. Build esegue tutti gli `Each`.
3. I canali calcolano nomi, percorsi, parametri e OpenAPI. Poi girano i `Ready`.
4. Girano gli `Init`. Con `--help` non girano, così non serve un DB.
5. Con degli argomenti, `Main` esegue il comando della CLI. Senza argomenti, se c'è almeno uno `Start`, partono tutti.
6. Alla fine si chiudono le risorse, partendo dall'ultima aperta.

`Build`, `Handler` e `Spec` arrivano solo al punto 3, quindi non fanno girare `Init` e `Start`. **OpenAPI si può generare senza aprire il DB**, se `New` e il codice che prepara l'app non lo usano.

## 8. Canali

**I canali sono fissi: HTTP, CLI, MCP e cron.** Nell'`App` si mettono solo quelli che servono. Solo gowuwu può aggiungerne altri: le funzioni usate dai canali richiedono un tipo del package `internal/channel`, quindi **un canale scritto da altri non compila**.

| Canale | Nell'`App` | Su un comando |
| --- | --- | --- |
| HTTP | `web.Routes[App]` | `.Get`, `.Post`, `.Put`, `.Patch`, `.Delete` |
| CLI | `cli.CommandLine[App]` | `.CLI()` |
| MCP | `mcp.Tools[App]` | `.MCP()`, `.MCP(mcp.ReadOnly)` |
| cron | `cron.Jobs[App]` | `.Cron("@every 1h")` |

MCP funziona via stdio, con `todoapp mcp`, oppure su HTTP:

```go
a.Mount("POST /mcp", a.MCPHandler())
```

### HTTP

- `a.Handle("GET /health", handler)` aggiunge un normale handler `net/http`, protetto dalle regole che ha sopra. Con `a.Call(r.Context(), ...)` può chiamare un comando, che usa lo stesso utente della richiesta.
- `a.Mount(...)` aggiunge l'handler di un altro canale. Le regole girano una volta sola, sui comandi che esegue.
- `a.Middleware(...)` aggiunge dei normali middleware `net/http`.
- `a.Handler()` restituisce un `http.Handler` senza aprire porte. `a.Spec()` restituisce OpenAPI, che di solito è su `/openapi.json`.

### WebSocket

Un WebSocket inizia con una richiesta HTTP. Non è quindi un altro canale, e si usa `Handle` con una libreria WebSocket:

```go
a.Branch().SignedIn().Handle("GET /ws", handler) // senza login: 401
```

- Per ogni messaggio, l'handler può chiamare `a.Call(r.Context(), ...)`, con lo stesso utente della richiesta.
- **Se il login usa un cookie, l'handler deve controllare l'`Origin`.** Altrimenti un altro sito può aprire la connessione a nome dell'utente.
- Se deve inviare dati solo il server, basta un comando con un output `gowuwu.Stream[T]`. HTTP usa SSE se il client lo chiede.

### Code e bot

Non serve un canale: bastano `Start` e `Call`. Qui `subscribe` è la funzione della coda:

```go
a.Start(func(ctx context.Context) error {
	return subscribe(ctx, func(msg Message) error {
		var in todos.NewTodo
		if err := json.Unmarshal(msg.Data, &in); err != nil {
			return err
		}
		ctx := gowuwu.WithInput(ctx, auth.Credentials{Token: msg.Token}) // dagli header del messaggio
		_, err := a.Call(ctx, todos.TodoCommands.Create, in)
		return err
	})
})
```

- Se un bot ha già verificato l'utente, usa `auth.WithUser(ctx, user)` al posto di `WithInput`.
- Per ogni comando si scrivono la lettura del messaggio e la `Call`. Questo codice decide anche quando confermare o ripetere un messaggio.

## 9. Il prototipo

È in [`prototypes/v0.2/`](prototypes/v0.2/). I test si lanciano con `go test ./...` da [`gowuwu/`](prototypes/v0.2/gowuwu/), da [`example/`](prototypes/v0.2/example/) e da [`playground/`](prototypes/v0.2/playground/). Il playground è una todo app vera da provare a mano: vedi il suo [README](prototypes/v0.2/playground/README.md). Su Go 1.27.4 passano anche con `-race`, `-trimpath`, `-ldflags=-s` e senza ottimizzazioni.

**Funzionano:**

- **Comandi:** `Add`, `Call`, `Command`, `CheckAll`, un'implementazione che cambia un solo comando e due valori della stessa interfaccia in due rami.
- **Tag e output:** i tag validi, i blocchi all'avvio della sezione 3 e la lettura del tag giusto su ogni canale, nei comandi e nelle regole.
- **Errori, con la sintassi alternativa:** status, messaggio, dati, header, `errors.Is`, `errors.AsType`, errori del DB con `%w` ed errori non dichiarati.
- **Regole:** ordine, input, stessi valori del comando e 401 prima degli errori dell'input. I tentativi di falsificare il login da body, query, MCP, CLI, WebSocket e coda sono tutti bloccati.
- **`Exposed` e `cmd.Wrap`:** stesso risultato con l'estensione prima o dopo i canali, anche con `Command` e `Handle`. Le regole aggiunte leggono path, query e header, e in OpenAPI ci sono solo sul comando scelto. Se `Each` cambia un nome, CLI, MCP e OpenAPI usano quello nuovo.
- **Estensioni:** `auth`, `ops` e `health`. `auth` e `ops` funzionano anche in un'app con la sola CLI e non dipendono da nessun canale né da `net/http`.
- **Avvio:** `Init` prima di `Start` e chiusura alla fine. `Init` non gira con `--help`. `Exec`, usata da `Run`, dà errore su un ramo, come `Handler` e `Spec`.
- **HTTP:** status, header, cookie, lista, CSV, `Handle` e `Mount`.
- **CLI:** conferma, opzioni con un altro nome e logout senza mostrare il cookie.
- **MCP e cron:** chiamate MCP via HTTP, riuscite e con errori, e cron con `@every`.
- **Canali fissi:** da un altro modulo, importare `internal/channel` o passare altri valori alle sue funzioni non compila.
- **Coda:** `Start` e `Call`, con messaggi simulati.
- **WebSocket:** un'implementazione minima su HTTP/1.1, con 401, 403 per un `Origin` sbagliato, 101 e più messaggi sulla stessa connessione.
- **OpenAPI:** `openapi-typescript` 7.4.4 e TypeScript 5.6.3 danno le union esatte per `Archive` e per il login di `auth`. Anche `max` e `Retry-After` hanno il tipo giusto.

**Non sono stati provati:**

- stream, MCP via stdio e cron con orari in cinque parti, che il prototipo accetta ma non esegue;
- WebSocket con il login tramite cookie, un browser, una libreria o HTTP/2;
- il `oneOf` in TypeScript e, nella sintassi alternativa, un codice valido scelto con il tag `code` e un metodo `Error()` scritto a mano.

MCP è solo una base: per esempio, non ha ancora `initialize` né le sessioni. La validazione conosce solo `required`, `min`, `max` e `omitempty`. Le altre parti che mancano sono nella sezione 10.

## 10. Domande aperte

### 1. Come si dichiarano gli errori di un comando?

**È la domanda più importante.** Go non può ricavarli leggendo il codice, quindi da qualche parte vanno scritti. La soluzione deve rispettare queste regole:

- Gli errori appartengono al comando, senza codice scritto solo per elencarli.
- OpenAPI ha un enum preciso dei codici.
- Chi registra un comando non deve conoscere i suoi errori.

Con un normale `error` non c'è ancora una soluzione. **L'alternativa è scriverli nella firma.** È la sintassi usata dal prototipo, ma non è ancora una scelta:

```go
List(c *app.Ctx[gowuwu.NoInput]) (Page, gowuwu.NoErrors)
Get(c *app.Ctx[TodoID]) (Todo, gowuwu.Err[TodoNotFound])
Archive(c *app.Ctx[TodoID]) (Todo, gowuwu.Err2[TodoNotFound, AlreadyArchived])
```

Se la scegliamo, sostituisce anche il modo di definire gli errori della sezione 4, così ne resta uno solo:

```go
type TodoNotFound struct{ gowuwu.NotFound[TodoNotFound] } // todo_not_found, "todo not found"

type NoCredit struct {
	gowuwu.Fail[NoCredit] `status:"402" message:"no credit left"`
}

type TooManyTodos struct {
	gowuwu.Limited[TooManyTodos]
	RetryAfter int `http:"header=Retry-After"`
	Max        int
}
```

- Tra `[]` si scrive il nome della struct stessa. Da lì vengono codice e messaggio. Accanto a `gowuwu.Fail`, `status` sceglie lo status, mentre `code` e `message` cambiano gli altri due valori. `code` serve anche a tenere lo stesso codice quando si rinomina la struct. Per un messaggio che dipende dai dati si scrive `Error()`.
- Gli shortcut sono gli stessi della sezione 4. Per gli altri status si usa `gowuwu.Fail`.
- Le firme vanno da `Err` a `Err8`, perché in Go un tipo non può avere un numero variabile di parametri. A una firma lunga si può dare un nome: `type ArchiveErrors = gowuwu.Err2[TodoNotFound, AlreadyArchived]`.
- Nel comando si può restituire qualsiasi `error`. Chi chiama usa `errors.Is(err, todos.TodoNotFound{})` o `errors.AsType[todos.TooManyTodos](err)`.
- **Non compilano:** un semplice `error` nella firma passata ad `Add`, un tipo che non è un errore ed errori diversi, o in un altro ordine, tra interfaccia e implementazione.
- **Bloccano l'avvio:** un nome sbagliato tra `[]`, uno status mancante, un codice non valido e due errori di un comando con lo stesso codice.

| Pro | Contro |
| --- | --- |
| tutto quello che dà un comando è nella firma | la firma è più lunga, e si scrive due volte |
| nessun codice scritto solo per elencare gli errori | il numero in `Err2` cambia con gli errori, fino a un massimo di 8 |
| un errore si definisce in una riga | il suo nome si scrive due volte |
| dati e header degli errori sono in OpenAPI | senza errori propri serve `gowuwu.NoErrors` |
| errori diversi tra interfaccia e implementazione non compilano | Go non controlla quali errori restituisce davvero il codice |
| | nel codice generico c'è un possibile bug di Go |

**Il possibile bug** è in Go 1.27.4. Riguarda solo il codice generico che trasforma `Err` in un normale `error`, quando la lista di errori è ancora generica:

```go
func run[O any, T L](f func() (O, Err[T])) (O, error) {
	return f() // sbagliato: poi ==, errors.AsType e una type assertion possono fallire
}
```

Succede anche con `v, err = f()` verso risultati con un nome. Con `v, err := f()` e poi `return v, err` funziona, quindi il framework fa così. Anche le forme normali dei comandi funzionano. Il rischio resta per chi scrive codice generico sopra `Err`.

Per vederlo si lancia `go test -v` in [`prototypes/v0.2/checks/go-error-bug`](prototypes/v0.2/checks/go-error-bug/): le righe con `ok=false` sono i casi sbagliati. Va ridotto a un esempio minimo e provato con altre versioni di Go e gotip. Poi va cercato tra le issue di Go e, se non c'è, segnalato. Il test va anche aggiunto alla CI. **Per scegliere la sintassi non serve aspettare la correzione.**

### 2. Cosa fanno `Init`, `Start` e `Config` su un ramo?

Riguardano tutta l'app, ma compilano anche su un ramo. Bloccarli lì, come `Run`, romperebbe le estensioni che li usano. Nel prototipo funzionano e valgono per tutta l'app.

### 3. Come chiamiamo il tipo `gowuwu.Command`?

È il tipo che riceve `Each`. Si chiama come il metodo `a.Command(...)`, che mantiene il suo nome. **Va quindi rinominato il tipo.**

### 4. Come può una regola aggiungere header alla risposta?

Ora non può. Potrebbe avere un output, come i comandi. Se regola e comando impostano lo stesso header, la proposta è che **vinca la regola**, come un middleware che scrive dopo `next`. Va provato, per capire quanto può confondere.

### 5. Cosa manca al lifecycle?

Va descritto come API pubblica, partendo dall'ordine di una chiamata (sezione 3) e da quello di avvio (sezione 7). Per ogni fase va scritto cosa succede se fallisce e quale errore riceve il client. Restano da decidere:

- **MCP via stdio:** `todoapp mcp` è un comando della CLI o avvia l'app? Da questo dipende se partono gli `Start` e cron.
- **`Call` prima di `Init`:** è permessa? Se il comando usa una risorsa non ancora aperta, ora l'errore può essere poco chiaro.
- **Spegnimento:** cosa succede a uno stream, a un job di cron o a una sessione MCP ancora aperti? Un secondo SIGTERM forza l'uscita?
- **App pronta:** si può sapere quando gli `Init` sono finiti e i canali sono in ascolto, per esempio in un health check?
- **Test:** le risorse si aprono e chiudono a mano o con `t.Cleanup`?
- **Conferma:** il testo usa i valori di prima o di dopo `InTransform`? Nel prototipo usa quelli di prima.

### 6. Cosa manca al prototipo?

Queste parti sono nel design, ma vanno ancora scritte e provate:

- i metodi sull'output, più `HTTP(*web.Request)` e `MCP(*mcp.Request)` sull'input;
- `NewError`, i suoi shortcut e gli errori con `Unwrap`, se restano dopo la scelta della domanda 1;
- `Validate` e tutti i tag di `go-playground/validator`;
- `Release`;
- gli exit code della CLI in base allo status dell'errore.

### 7. Aggiungiamo gRPC?

Va prima fatto un prototipo, e si aggiunge **solo se resta semplice**. Starebbe in un modulo separato, così chi non lo usa non ne scarica le dipendenze.

**La proposta è usare solo `api.proto`.** `todoapp grpc proto` lo genera dalle struct, e il file va nel repo. Contiene già numeri, tipi e campi `reserved`, quindi non serve un lock. I client usano questo file. Anche il server legge da lì i numeri dei campi, senza codice generato.

In una piccola prova con `grpc-go` e `protowire`, che non è nel repo:

- aggiungendo un campo, i numeri degli altri non cambiano;
- un campo tolto diventa `reserved`, e cambiare il tipo di un campo blocca la generazione;
- un client Protobuf standard funziona sia con il file attuale sia con il primo.

Da sapere:

- **I numeri sono salvati solo in `api.proto`.** Se il file si perde e si rigenera, possono cambiare senza errori. La CI deve quindi confrontarlo con quello su `main`.
- Se il file non corrisponde alle struct, deve fallire un test o l'avvio. Il comando che lo genera deve però funzionare anche in quel caso.
- Il programma deve includere il file, per esempio con `go:embed`. La prima volta va creato vuoto, altrimenti non compila.
- Rinominare un campo equivale a toglierlo e aggiungerne uno nuovo. I vecchi client non lo leggono più.

Vanno provati il vero `auth`, campi annidati, liste, mappe, date, campi facoltativi, stream, errori con dati e client generati con `protoc`. Bisogna anche decidere come trasformare i nostri errori in codici gRPC.
