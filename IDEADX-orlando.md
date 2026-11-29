# gowuwu: proposta di Orlando

È un'alternativa a `IDEADX.md`, che resta com'è. Qui ci sono solo le parti che cambiano. Il resto, come il binding dell'input e i tag di validazione, per ora rimane come in `IDEADX.md`.

L'idea: **i comandi si definiscono prima, in un'interfaccia**. La firma dice cosa vuole il comando e cosa dà.

```go
Archive(c *app.Ctx[TodoID]) (Todo, error)
//              input       output
```

**Come dichiarare gli errori di un comando è ancora da decidere.** La sezione 2 propone una sintassi alternativa, già usata dal prototipo in `prototypes/orlando/`. Gli altri esempi usano un normale `error`, quindi nelle firme e negli errori sono diversi dal codice del prototipo.

| | `IDEADX.md` | Qui |
| --- | --- | --- |
| Comandi | metodi di una struct | metodi di un'interfaccia, implementati da una struct |
| Registrazione | `app.Add(todos.Create)` | `app.Add(api.TodoCommands.Create)` |
| Chiamata dal codice | `app.Call(ctx, todos.Create, in)` | `app.Call(ctx, api.TodoCommands.Create, in)` |
| Errori del comando | `Errors()` sull'input e `gowuwu.Errors[T]` | da decidere. Alternativa: nella firma (sezione 2) |
| Errori nuovi | 8 tipi, più `.With(web.Status(402))` | `gowuwu.NewError(402, "no_credit", "no credit left")`, più gli shortcut |
| Codici degli errori in OpenAPI | non ci sono | un enum preciso per ogni comando e status |
| Body della risposta | il campo `Body` | i campi senza tag |
| Conferma | `.Confirm("... {id}?")` nella catena | nel metodo `CLI()` dell'input |
| Gruppi | `app.Group()`, e `*gowuwu.Group` nelle estensioni | `app.New()`: un'altra `App`, anche nelle estensioni |
| Estensioni | una funzione che riceve un `*gowuwu.Group`, senza i metodi delle altre estensioni | una funzione che riceve un'`App` e può fare tutto, anche senza HTTP |
| Da incorporare in `App` | `gowuwu.App[App]` | `gowuwu.Core[App]`. `gowuwu.App` è l'unica app già pronta e ha solo il core |

## 1. I comandi

```txt
app/app.go       App e Ctx
api/todos.go     interfaccia, input, output ed errori
todos/todos.go   implementazione
main.go          collega tutto
```

`api/todos.go`:

```go
type TodoCommands interface {
	List(c *app.Ctx[gowuwu.NoInput]) (Page, error)
	Create(c *app.Ctx[NewTodo]) (Created, error)
	Get(c *app.Ctx[TodoID]) (Todo, error)
	Archive(c *app.Ctx[TodoID]) (Todo, error)
	Delete(c *app.Ctx[DeleteTodo]) (gowuwu.NoOutput, error)
}
```

`todos/todos.go`:

```go
type Service struct{ db *DB }

func (s *Service) Create(c *app.Ctx[api.NewTodo]) (api.Created, error) {
	if c.In.Title == "inbox" {
		return api.Created{}, api.ErrTitleReserved
	}
	todo, err := s.db.Insert(c, c.In.Title, c.Ext().MustUser().Name)
	return api.Created{Location: fmt.Sprintf("/todos/%d", todo.ID), Todo: todo}, err
}

func (s *Service) Get(c *app.Ctx[api.TodoID]) (api.Todo, error) {
	return s.db.Get(c, c.In.ID)
}
```

`main.go`:

```go
a := gowuwu.NewApp[app.App](
	web.Config{Addr: ":8080"},
	auth.Config{FindUser: db.FindUser},
)
a.Bind[api.TodoCommands](todos.New(db)) // chi implementa i comandi

t := a.New().Path("/todos")
t.Add(api.TodoCommands.List).Get("").CLI()
t.Add(api.TodoCommands.Create).Post("").SignedIn().CLI()
t.Add(api.TodoCommands.Get).Get("/{id}").CLI()
t.Add(api.TodoCommands.Archive).Post("/{id}/archive")
t.Add(api.TodoCommands.Delete).Delete("/{id}").CLI()

a.Run()
```

- `Bind` dice quale valore implementa l'interfaccia. Se manca un metodo o una firma è sbagliata, **non compila**.
- `Add` registra un comando. Non lo espone: lo fanno `.Post`, `.CLI` e gli altri canali.
- Nell'interfaccia ci sono solo comandi, e vanno aggiunti tutti con `Add`, anche quelli senza canali. **Se ne dimentichi uno, l'app non parte.**
- Se manca un `Bind`, l'app non parte e `Handler()` restituisce un errore. Non serve però per generare OpenAPI.
- Le interfacce dei comandi si chiamano `TodoCommands`, `UserCommands` e così via, così si capisce cosa sono.
- Il nome pubblico viene dall'interfaccia, senza `Commands`, e dal metodo: `TodoCommands.Create` diventa `todo.create`. Sulla CLI è `todoapp todo create`.

### Chiamare un comando

```go
created, err := a.Call(ctx, api.TodoCommands.Create, api.NewTodo{Title: "Milk"})
// created.Title, created.Location
```

- Input e output sono tipizzati. Con un input sbagliato non compila.
- Regole e validazione valgono sempre. Chiamare a mano un metodo dell'implementazione, invece, le salta.
- Chi chiama non conosce l'implementazione, quindi non si creano import ciclici.
- `Call` restituisce l'errore originale.
- Un comando non può chiamare un altro comando.

`a.Call().Todo.Create(...)` non si può fare partendo da un'interfaccia: Go non crea campi o metodi mentre il programma gira, quindi servirebbe codice generato o scritto a mano. Con le interfacce nel package `api`, `api.TodoCommands.Create` ci si avvicina.

### Collegare un comando aggiunto da un'estensione

`Add` aggiunge un comando nuovo. `Command` ritrova un comando già aggiunto, per esempio da un'estensione, così puoi collegarlo ai canali:

```go
a.Command(auth.SessionCommands.SignIn).Post("/session").CLI()
```

Anche qui il comando è tipizzato: non serve scriverne il nome in una stringa. Se non è stato aggiunto, l'app non parte.

### Altri vantaggi

- **OpenAPI senza DB.** Con la sintassi alternativa ci sono anche gli errori dei comandi.
- **Test semplici:** a `Bind` si passa un'implementazione finta.
- **Si può cambiare un solo comando**, per esempio per aggiungere una cache. Gli altri passano all'originale:

```go
type cached struct{ api.TodoCommands }

func (t cached) Get(c *app.Ctx[api.TodoID]) (api.Todo, error) {
	// cache, poi t.TodoCommands.Get(c)
}

a.Bind[api.TodoCommands](cached{todos.New(db)})
```

## 2. Errori

### Definire un errore

```go
var (
	ErrTodoNotFound    = gowuwu.NotFound("todo_not_found", "todo not found")
	ErrAlreadyArchived = gowuwu.Conflict("already_archived", "already archived")
	ErrTitleReserved   = gowuwu.Invalid("title_reserved", "title reserved")
	ErrNoCredit        = gowuwu.NewError(402, "no_credit", "no credit left")
)
```

- Un errore ha **status, codice e messaggio**. Il codice è per i client, il messaggio per le persone.
- `NotFound(code, message)` è solo uno shortcut di `NewError(404, code, message)`. Lo stesso vale per `Invalid` (400), `Unauthenticated` (401), `Forbidden` (403), `Conflict` (409), `Limited` (429), `Unavailable` (503) e `Timeout` (504).
- Non ci sono più `Kind`, `.With`, `web.Status` e `gowuwu.Errors[T]`.
- Per ora un errore con dei dati resta una struct con `Unwrap`, come in `IDEADX.md`.

### Dichiarare gli errori di un comando: da decidere

Qualunque sia la sintassi:

- Gli errori appartengono al **comando**. Non stanno sull'input, sul service, nella registrazione o in un registro globale.
- Non servono una struct e un metodo fatti solo per elencarli.
- OpenAPI ha un enum preciso dei codici, che in TypeScript diventa una union di stringhe.
- Chi registra un comando non deve conoscere i suoi errori.

Go non può ricavare gli errori leggendo il codice di una funzione, quindi da qualche parte vanno scritti. Finché non si sceglie dove, questi obiettivi non sono ancora risolti con il normale `error` degli altri esempi.

### Come devono apparire in OpenAPI e TypeScript

```json
{"title": "Conflict", "status": 409, "code": "already_archived", "detail": "already archived"}
```

Per ogni comando e status, `code` è un enum con i soli codici possibili:

```yaml
"409":
  content:
    application/problem+json:
      schema:
        properties:
          code: {type: string, enum: [already_archived, todo_locked]}
```

`openapi-typescript` lo trasforma in una union di stringhe:

```ts
code: "already_archived" | "todo_locked";
```

Se uno status ha errori con e senza dati nel body, lo schema è un `oneOf`.

### Sintassi alternativa: errori nella firma

È una proposta, **non una scelta già fatta**. È quella usata dal prototipo. Sostituirebbe anche il modo di definire gli errori visto sopra: non ci sarebbero due modi.

```go
Archive(c *app.Ctx[TodoID]) (Todo, gowuwu.Err2[TodoNotFound, AlreadyArchived])
//              input       output             errori
```

#### Definire un errore

Un errore è una struct. Nel caso normale **basta una riga**:

```go
type TodoNotFound struct{ gowuwu.NotFound[TodoNotFound] }       // 404
type AlreadyArchived struct{ gowuwu.Conflict[AlreadyArchived] } // 409
type TodoLocked struct{ gowuwu.Conflict[TodoLocked] }           // 409
type TitleReserved struct{ gowuwu.Invalid[TitleReserved] }      // 400
```

Tra `[]` si scrive il nome della struct stessa, come in `gowuwu.Core[App]`. Codice e messaggio vengono da quel nome: `TodoNotFound` diventa `todo_not_found` e "todo not found".

Per qualsiasi altro status si usa `gowuwu.Fail`:

```go
type NoCredit struct {
	gowuwu.Fail[NoCredit] `status:"402" message:"no credit left"`
}
```

- `NotFound` è solo uno **shortcut** di `Fail` con lo status 404. Lo stesso vale per `Invalid` (400), `Unauthenticated` (401), `Forbidden` (403), `Conflict` (409), `Limited` (429), `Unavailable` (503) e `Timeout` (504).
- I tag `code` e `message` cambiano codice e messaggio. Per un messaggio che dipende dai dati si scrive un normale metodo `Error()`.
- Rinominare la struct cambia anche il codice. Se i client lo usano già, il vecchio codice si tiene con `code:"..."`.
- Non ci sono più `Kind`, `.With`, `web.Status`, `Unwrap` e `gowuwu.Errors[T]`.

**Un errore con dei dati segue le regole degli output:** i campi senza tag vanno nel body, gli altri negli header.

```go
type TooManyTodos struct {
	gowuwu.Limited[TooManyTodos]     // 429
	RetryAfter int `header:"Retry-After"`
	Max        int // nel body: "max": 500
}

return api.Created{}, api.TooManyTodos{Max: 500, RetryAfter: 60}
```

#### Dichiarare gli errori nella firma

Gli errori si scrivono **direttamente nella firma**, senza una struct o un metodo fatti solo per elencarli:

```go
List(c *app.Ctx[gowuwu.NoInput]) (Page, gowuwu.NoErrors)
Get(c *app.Ctx[TodoID]) (Todo, gowuwu.Err[TodoNotFound])
Archive(c *app.Ctx[TodoID]) (Todo, gowuwu.Err3[TodoNotFound, AlreadyArchived, TodoLocked])
```

`Err` ha un errore, `Err2` due, e così via fino a `Err8`. Il numero serve perché in Go un tipo non può avere un numero variabile di parametri.

Se la firma diventa lunga, si può darle un nome con un normale alias di Go:

```go
type ArchiveErrors = gowuwu.Err3[TodoNotFound, AlreadyArchived, TodoLocked]

Archive(c *app.Ctx[TodoID]) (Todo, ArchiveErrors)
```

Nel comando si usano come normali errori:

```go
func (s *Service) Archive(c *app.Ctx[api.TodoID]) (api.Todo, api.ArchiveErrors) {
	todo, err := s.db.Get(c, c.In.ID)
	if err != nil {
		return api.Todo{}, err
	}
	if todo.Archived {
		return api.Todo{}, api.AlreadyArchived{}
	}
	return s.db.Archive(c, todo.ID)
}
```

- Un `error` qualsiasi si può restituire così com'è. Chi chiama può usare `errors.Is(err, api.TodoNotFound{})` e, per leggere i dati, `errors.AsType[api.TooManyTodos](err)`.
- **Non compilano:** un semplice `error` nella firma passata ad `Add`, un tipo che non è un errore dentro `Err2` e un'implementazione con errori diversi da quelli dell'interfaccia. Anche l'ordine deve essere lo stesso; un alias evita di riscriverlo.
- **Bloccano l'avvio:** un nome sbagliato tra `[]`, uno status mancante, un codice non valido e due errori diversi con lo stesso codice nello stesso comando.
- Gli errori delle regole, come quello di `.SignedIn()`, e quelli di validazione si aggiungono da soli.

Go non può controllare quali errori restituisce davvero il codice. Per questo **i canali mostrano solo gli errori dichiarati** e quelli del framework. Se un comando ne restituisce un altro, il client riceve un 500 generico e il log dice quale manca.

#### Pro e contro

| Pro | Contro |
| --- | --- |
| tutto quello che dà un comando è nella firma | la firma è più lunga, e si scrive nell'interfaccia e nell'implementazione |
| non servono struct o metodi solo per elencare gli errori | il numero in `Err2` ed `Err3` cambia con gli errori, fino a un massimo di 8 |
| un errore si definisce in una riga | il suo nome si scrive due volte: `TodoNotFound struct{ gowuwu.NotFound[TodoNotFound] }` |
| i dati e gli header dell'errore, come `max` e `Retry-After`, sono in OpenAPI | un semplice `error` non basta: senza errori propri serve `gowuwu.NoErrors` |
| con errori diversi tra interfaccia e implementazione, non compila | Go non controlla quali errori restituisce davvero il codice |
| | nel codice generico c'è il possibile bug di Go descritto nella sezione 7 |

## 3. Output

**I campi senza tag sono il body.** Quelli con `status` o `header` sono i dettagli della risposta.

```go
type Created struct {
	Status   int    `status:"201"`
	Location string `header:"Location"`
	Todo            // body: {"id":1,"title":"Milk","by":"ada"}
}

type Saved struct {
	Status int `status:"200,201"` // il comando sceglie. Zero vuol dire il primo
	Todo
}

type Page struct {
	Link  string `header:"Link"`
	Todos []Todo `body:"*"` // questo campo è tutto il body: [...]
}

type CSV struct {
	Type string `header:"Content-Type" default:"text/csv"`
	Data []byte `body:"*"`
}

type LoggedOut struct { // nessun campo senza tag: niente body, 204
	Session http.Cookie `header:"Set-Cookie"`
}
```

- Vale per ogni struct, quindi anche per una normale `Todo`: non ha tag, perciò è tutta body. `Body` non è un nome speciale.
- `body:"*"` serve quando il body è una lista, un numero o dei byte. Non si usa `body:""`, perché sull'input vuol già dire "questo campo arriva dal body".
- Uno status fuori dal tag diventa un 500. Il comando però è già stato eseguito, quindi va trovato nei test.
- Bloccano l'avvio: un cookie senza tag, `body:"*"` insieme ad altri campi del body, due campi del body con lo stesso nome, e un tipo incorporato con un JSON tutto suo, come `time.Time`.
- Se l'output e il tipo incorporato hanno entrambi `Status`, nel body resta quello del tipo incorporato. Nel codice, `out.Status` è lo status HTTP e `out.Order.Status` è l'altro.
- Se dimentichi `header:"Location"`, il campo finisce nel body. Si vede in OpenAPI, ma l'app parte.

**Un canale riceve solo il body.** Status, header e cookie li riceve solo se li chiede, come fa `web`. Così un canale nuovo non mostra per sbaglio il cookie del login.

## 4. Un metodo per canale

Per i casi che i tag non coprono, input e output possono avere un metodo per canale, come `HTTP()` e `CLI()`. Riceve un oggetto di quel canale, con i suoi metodi utili. La conferma sulla CLI si scrive qui:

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

- Dal nome si capisce chi usa la conferma: la CLI. HTTP non la vede.
- **`Confirm` prepara la domanda, e la CLI la fa dopo la validazione.** Con un input sbagliato mostra subito l'errore, senza chiedere niente.
- L'ordine è: lettura dell'input, metodo del canale, `InTransform`, validazione, domanda, comando. Il testo usa quindi i valori di prima di `InTransform`.
- Se serve anche su MCP, si scrive anche `MCP(r *mcp.Request) error`, con `r.Confirm(...)`.
- Se più comandi usano lo stesso input, il metodo vale per tutti. Per questo `Delete` ha un input suo.
- **I controlli di sicurezza non devono stare solo qui**, perché gli altri canali e `Call` li salterebbero. Vale anche per la firma di un webhook.

## 5. Una sola `App`

Non c'è più `Group`. `app.New()` crea **un'altra `App` sotto questa**, con gli stessi metodi:

```go
a := gowuwu.NewApp[app.App](...)
a.Use(ops.Log) // vale per tutta l'app

admin := a.New().Path("/admin").SignedIn() // vale solo qui sotto
admin.Add(api.UserCommands.Ban).Post("/ban")
```

La regola è una sola: **quello che metti su un'`App` vale per lei e per tutto quello che sta sotto**, non per chi sta sopra o accanto.

Un padre serve comunque: ha la configurazione, avvia i canali e li ferma. È però un'`App` come i figli.

`gowuwu.App` è già pronta e ha solo il core: **nessun canale, nemmeno HTTP**. Se servono altri metodi, si dichiara la propria `App` con le sole estensioni che si vogliono usare. Questa, per esempio, ha solo la CLI:

```go
type App struct {
	gowuwu.Core[App]
	cli.CommandLine[App]
	auth.Auth[App]
}

type Ctx[In any] = gowuwu.AppCtx[App, In]
```

Non c'è una `web.App` già pronta: HTTP è un'estensione come le altre. Per usarlo si aggiunge `web.Routes[App]`.

## 6. Estensioni: come i plugin di Elysia

**Un'estensione è una funzione che riceve un'`App`. Può fare tutto quello che fai tu.** Se le basta il core, riceve `*gowuwu.App` e non dipende da nessun canale:

```go
func Log(a *gowuwu.App) {
	a.Wrap(func(c *gowuwu.Call, next gowuwu.Next) error {
		start := time.Now()
		err := next(c)
		slog.Info("call", "channel", c.Channel(), "took", time.Since(start), "err", err)
		return err
	})
}

a.Use(Log)                        // tutta l'app, su ogni canale
admin.Use(Log)                    // solo admin e quello che sta sotto
admin.Add(api.UserCommands.Ban).Use(Log) // solo un comando
```

Un'estensione con delle opzioni è una funzione che ne restituisce un'altra. Nemmeno questa usa HTTP:

```go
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
```

| Per | Si usa |
| --- | --- |
| aggiungere comandi | `Bind` e `Add` |
| collegare un comando già aggiunto | `Command` |
| creare un'`App` sotto questa | `New` |
| usare altre estensioni | `Use` |
| eseguire codice intorno ai comandi | `Wrap(regola, errori...)` |
| vedere o modificare ogni comando prima dell'avvio | `Each` |
| fare un controllo finale prima dell'avvio | `Ready` |
| aprire una risorsa e chiuderla alla fine | `Init` |
| far girare qualcosa insieme all'app | `Start` |
| gestire gli argomenti del programma | `Main` |
| leggere la configurazione | `Config[Config]()` |
| bloccare l'avvio con un errore | `Fail` |
| salvare un'impostazione e rileggerla | `Set` e `Find` |

Un'estensione semplice usa solo quello che le serve. `Log`, per esempio, usa solo `Wrap`.

Anche la propria app si divide così, senza un altro concetto:

```go
func addTodos(a *app.App) {
	a.Add(api.TodoCommands.List).CLI()
	a.Add(api.TodoCommands.Create).SignedIn().CLI()
}

a.Use(addTodos)
```

### Quando un'estensione ha bisogno di un'altra

Se le servono i metodi di altre estensioni, **dichiara una sua `App` con quello che le serve**. Vale per tutte. Per esempio, a una rotta `/health` serve davvero HTTP:

```go
package health

type App struct {
	gowuwu.Core[App]
	web.Routes[App] // serve HTTP
}

func Check(a *App) {
	a.Handle("GET /health", handler)
}
```

Chi la usa scrive `a.Use(health.Check)`. Se nella sua `App` manca `web.Routes`, l'estensione non viene eseguita e l'app non parte. L'errore dice cosa aggiungere. Così un'estensione non attiva HTTP di nascosto, e **chi non usa quelle che lo richiedono non ne ha bisogno**.

### Aggiungere anche dei metodi

Per aggiungere un metodo alla catena, come `.SignedIn()`, o a `c.Ext()`, come `MustUser()`, serve una struct che contiene `gowuwu.Ext[S]`. L'utente la aggiunge alla sua `App` con una riga.

Questa è la differenza principale da Elysia. In TypeScript `.use()` può cambiare il tipo dell'app, in Go no: i metodi devono esistere quando il programma viene compilato.

`Setup` è facoltativo: **è un'estensione che parte da sola** quando la struct è in `App`. Così la stessa riga può aggiungere anche comandi, regole e tutto il resto.

Esempio: `auth` aggiunge i suoi metodi **e** i comandi per il login. **Non conosce nessun canale.**

```go
package auth

type User struct{ Name string }

type Config struct {
	FindUser func(ctx context.Context, token string) (User, error)
	Login    func(ctx context.Context, name, password string) (token string, err error)
}

var ErrSignIn = gowuwu.Unauthenticated("sign_in_first", "sign in first")

// I metodi

type Auth[S any] struct{ gowuwu.Ext[S] }

// Nella catena: .SignedIn()
func (a *Auth[S]) SignedIn() *S {
	return a.Wrap(func(c *gowuwu.Call, next gowuwu.Next) error {
		if _, err := user.Get(c); err != nil {
			return err
		}
		return next(c)
	}, ErrSignIn) // va anche in OpenAPI
}

// Nei comandi: c.Ext().MustUser()
func (a Auth[S]) MustUser() User { return user.Must(a.Ctx()) }

// Si calcola solo quando serve, di norma una volta per chiamata.
var user = gowuwu.NewValue(func(c *gowuwu.Call) (User, error) {
	token := c.Meta("Authorization") // un header su HTTP, --meta sulla CLI
	if token == "" {
		return User{}, ErrSignIn
	}
	return c.Config[Config]().FindUser(c, token)
})

// I comandi

func (*Auth[S]) Setup(a *gowuwu.App) {
	cfg := a.Config[Config]()
	if cfg.FindUser == nil {
		a.Fail("needs auth.Config{FindUser: ...}")
	}
	if cfg.Login != nil {
		a.Use(commands) // senza Login, niente comandi
	}
}

// App ha quello che serve a questi comandi: il core e i metodi di auth.
type App struct {
	gowuwu.Core[App]
	Auth[App]
}

type Ctx[In any] = gowuwu.AppCtx[App, In]

func commands(a *App) {
	a.Bind[SessionCommands](session{a.Config[Config]()})
	a.Add(SessionCommands.SignIn)
	a.Add(SessionCommands.Me).SignedIn()
}

type SessionCommands interface {
	SignIn(c *Ctx[Credentials]) (Token, error)
	Me(c *Ctx[gowuwu.NoInput]) (User, error)
}
```

L'estensione aggiunge i comandi e le loro regole. **I canali li sceglie chi la usa:**

```go
a.Command(auth.SessionCommands.SignIn).CLI()              // solo CLI
a.Command(auth.SessionCommands.Me).Get("/session").CLI()  // HTTP e CLI
```

Finché non li colleghi, questi comandi non sono esposti. Si possono però già chiamare dal codice, con le loro regole: `a.Call(ctx, auth.SessionCommands.Me, nil)`.

`Credentials`, `Token` e l'implementazione `session` si scrivono come in qualsiasi app. Il codice completo, con la sintassi alternativa degli errori, è in `prototypes/orlando/example/auth/auth.go`.

### Scrivere un canale

Un canale è un'estensione come le altre:

```go
package topic

type Config struct {
	Subscribe func(ctx context.Context, topic string, handle func(data []byte) error)
}

type Topics[S any] struct{ gowuwu.Ext[S] }

func (t *Topics[S]) Topic(name string) *S { return t.Link("topic", name) }

func (*Topics[S]) Setup(a *gowuwu.App) {
	cfg := a.Config[Config]()
	a.Start(func(ctx context.Context) error {
		for _, l := range a.Links("topic") {
			cfg.Subscribe(ctx, l.Address, func(data []byte) error {
				return l.Run(ctx, l.JSON(data), nil)
			})
		}
		<-ctx.Done()
		return nil
	})
}
```

Con `topic.Topics[App]` in `App` si scrive `.Topic("todos.new")`.

- `Link` collega il comando al canale. `Links` restituisce i comandi collegati.
- `l.Run` applica regole e validazione, come `Call`. Il terzo argomento è una funzione che riceve il body, oppure ogni elemento di uno stream. `nil` lo ignora.
- `l.JSON(data)` prepara una richiesta con un input JSON. Per un altro formato si crea una `gowuwu.Request`.
- `gowuwu.Request` ha tre funzioni facoltative per i casi difficili:
  - `Prepare` chiama il metodo del canale sull'input;
  - `Confirm` gira dopo la validazione, subito prima del comando;
  - `Details` riceve l'output intero, non solo il body.

`web`, `cli`, `mcp` e `cron` sono fatti nello stesso modo, con `Setup` e le API pubbliche. Alcuni usano anche funzioni pubbliche per casi avanzati, come `cmd.Expose`, o `Here`, `At` ed `Endpoint` per `web.Handle`. Un'estensione normale non ne ha bisogno.

## 7. Cosa è stato provato

Il prototipo è in `prototypes/orlando/` e parte da una copia del v0.1. I test si lanciano da `prototypes/orlando/example` con `go test ./...`. **Il prototipo usa la sintassi alternativa degli errori.** `NewError` e i suoi shortcut sono stati provati solo in una versione precedente. Funzionano:

- **Comandi:** `Bind`, `Add`, `Call` da un altro package e un'implementazione che cambia un solo comando. `Call` trova il comando dal contratto, senza `unsafe`.
- **Errori, con la sintassi alternativa:** struct da una riga, status, messaggio, dati e header. Anche `errors.Is`, `errors.AsType`, un errore restituito dal DB con `%w` e uno non dichiarato. Non sono stati provati un codice valido scelto con il tag `code` e un metodo `Error()` scritto a mano.
- **Errori di compilazione, con la sintassi alternativa:** `error` nella firma, un tipo che non è un errore, implementazione con errori diversi. L'alias compila. Con la versione precedente degli errori erano stati provati anche un'implementazione incompleta e un input sbagliato.
- **Errori all'avvio:** errori definiti male, comando dimenticato, `Bind` mancante, configurazione mancante o sconosciuta, `Command` su un comando non aggiunto ed estensione che ne richiede un'altra assente.
- **Estensioni:**
  - **Senza HTTP:** in un'app con la sola CLI funzionano `auth`, con login e utente, e `ops`. Tra le dipendenze di `auth`, `ops` e `topic` non ci sono `web` né `net/http`.
  - `auth` aggiunge metodi, regole e comandi. L'app li collega con `Command`, e la CLI non può eseguirli finché non sono collegati.
  - `ops` usa un'altra estensione e aggiunge `Init`, `Start` ed `Each`.
  - `health` dichiara di aver bisogno di HTTP. Se manca, l'app non parte.
  - Le regole valgono solo dove si usa l'estensione: tutta l'app, un'`App` sotto o un comando.
  - `Init` apre prima di `Start` e chiude alla fine. Nel prototipo c'è solo questo ordine, non tutto lo spegnimento descritto in `IDEADX.md`.
- **Canali:**
  - **HTTP:** status, header, cookie, lista, CSV, `Handle` e `Mount`.
  - **CLI:** conferma (sì, no, `--yes` e input non valido) e logout, che non mostra il cookie.
  - **MCP:** una chiamata riuscita e una con un errore, via HTTP.
  - **Cron:** solo con `@every`.
  - **`topic`:** si avvia, riceve i messaggi e si ferma. Nel test, senza un utente, `.SignedIn()` li blocca. Non è stato provato un messaggio accettato.
- **OpenAPI:** generato senza l'implementazione di `TodoCommands`. Con `openapi-typescript` 7.4.4 e TypeScript 5.6.3 sono esatte le union di `Archive` e del login di `auth`. Anche `max` e `Retry-After` hanno il tipo giusto. Il `oneOf` non è stato provato.

Gli stessi test passano con `-race`, `-trimpath`, `-ldflags=-s` e senza ottimizzazioni, su Go 1.27.4. Alcuni blocchi della sezione 3 sono stati provati solo in un test separato, `prototypes/orlando/checks/body`: due campi `Status`, cookie senza tag, tipi con un JSON tutto loro e `body:"*"` con altri campi.

### Attenzione: un problema di Go con la sintassi alternativa

Su Go 1.27.4 sembra esserci un bug del compilatore. Riguarda **solo il codice generico** che trasforma in un normale `error` un tipo come `gowuwu.Err`, quando la sua lista di errori è ancora generica. Nella prova separata:

```go
func run[O any, T L](f func() (O, Err[T])) (O, error) {
	return f() // sbagliato: poi ==, errors.AsType e una type assertion possono fallire
}
```

Succede con `return f()` e con `v, err = f()` verso risultati con un nome. Funziona con `v, err := f()` seguito da `return v, err`, quindi il framework fa così. Le forme normali dei comandi funzionano, anche quando l'implementazione è generica.

Per vederlo, da `prototypes/orlando/checks/go-error-bug` si lancia `go test -v`: le righe con `ok=false` sono i casi sbagliati. Prima di scegliere la sintassi alternativa, va provato anche sulle altre versioni di Go e segnalato al progetto Go, se non lo è già.

## 8. Da decidere o provare

1. **Le firme si scrivono due volte**, nell'interfaccia e nell'implementazione. Anche un comando piccolo ha bisogno di un'interfaccia.
2. **Come dichiarare gli errori di un comando** (sezione 2). La firma è solo una proposta.
3. **Un'estensione non può attivarne un'altra che manca in `App`**: può solo richiederla. È una scelta, per non esporre canali di nascosto.
4. **Funzioni legate a un canale facoltativo:** oggi un'estensione non può dire "se c'è HTTP, aggiungi anche questa rotta". Può offrirla in una funzione separata, come `health.Check`, che usa solo chi la vuole.
5. **MCP e cron nel prototipo sono incompleti.** Gli stream non sono stati provati con questo design. `MCP(*mcp.Request)` e i metodi `HTTP()` ancora non esistono, e sull'output manca anche `CLI()`.
6. **`Init` nei test:** `IDEADX.md` usa `app.Init(ctx)` anche per aprire le risorse nei test. Qui `Init` registra una risorsa, quindi per i test serve un altro nome. `NewResource`, invece, manca nel prototipo.
7. **Interfacce:** quelle generiche (`Crud[T]`) vengono rifiutate. Se `Both` incorpora `Dotted`, `Both.Run` e `Dotted.Run` sono comandi diversi. Ogni interfaccia ha una sola implementazione per app.
8. **Nomi delle funzioni:** il framework riconosce `api.TodoCommands.Create` dal nome che Go dà alla funzione, un formato che Go non garantisce. Se non lo riconosce, l'app non parte. Va provato a ogni nuova versione di Go.
9. **`Location` ripete il path** scelto da chi registra. Si potrebbe ricavare da `api.TodoCommands.Get`, ma è solo un'idea.
10. **Nomi:** `Core`, `Bind`, `Command`, `New`, `Wrap` e `Link` si possono ancora cambiare. Vale anche per quelli della sintassi alternativa.
