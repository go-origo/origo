# gowuwu

**gowuwu prende dei comandi e li collega a uno o più canali**, come HTTP, CLI, MCP o uno scritto da te. I comandi si definiscono prima, in un'interfaccia. La firma dice cosa vuole il comando e cosa dà:

```go
Archive(c *app.Ctx[TodoID]) (Todo, error)
//              input       output
```

**Come dichiarare gli errori di un comando è ancora da decidere.** La sezione 2 propone una sintassi alternativa, usata dal prototipo in `prototypes/orlando/`. Gli altri esempi usano un normale `error`, quindi firme ed errori sono diversi da quelli del prototipo.

> **@orls0xF:** accetto le note di @akiidjk, comprese le proposte in `OPEN_QUESTIONS.md`, con una precisazione sui file (sezione 1). Restano cinque domande:
>
> - serve `Bind`? (sezione 1)
> - i tag possono iniziare con il nome del canale? (sezione 1)
> - un tag al posto del campo `Body`? (sezione 3)
> - servono due forme di regola? (sezione 6)
> - `Expose` è solo un altro nome per `Link`? (sezione 6)
>
> Dove una nota accettata e il testo dicono cose diverse, **vale la nota**. Per le cinque domande non c'è ancora una scelta. Decise queste cose, mettiamo tutto nel testo e togliamo le note.

## 1. I comandi

**Tutto quello che riguarda una cosa sta nello stesso file:** interfaccia, input, output, errori e codice dei comandi.

```txt
app/app.go       App e Ctx
todos/todos.go   tutto sulle todo
users/users.go   tutto sugli utenti
main.go          collega tutto
```

In alto ci sono l'interfaccia e quello che usano più comandi. Poi **ogni comando ha accanto il suo input, il suo output e i suoi errori**.

`todos/todos.go`:

```go
package todos

type TodoCommands interface {
	List(c *app.Ctx[gowuwu.NoInput]) (Page, error)
	Create(c *app.Ctx[NewTodo]) (Created, error)
	Get(c *app.Ctx[TodoID]) (Todo, error)
	Archive(c *app.Ctx[TodoID]) (Todo, error)
	Delete(c *app.Ctx[DeleteTodo]) (gowuwu.NoOutput, error)
}

type Service struct{ db *DB }

func New(db *DB) *Service { return &Service{db} }

// ---- usati da più comandi

type Todo struct {
	ID       int
	Title    string
	By       string
	Archived bool
}

type TodoID struct {
	ID int `validate:"required"`
}

var ErrTodoNotFound = gowuwu.NotFound("todo_not_found", "todo not found")

// ---- create

type NewTodo struct {
	Title string `validate:"required,max=100"`
}

type Created struct {
	Status   int    `status:"201"`
	Location string `header:"Location"`
	Todo
}

var ErrTitleReserved = gowuwu.Invalid("title_reserved", "title reserved")

func (s *Service) Create(c *app.Ctx[NewTodo]) (Created, error) {
	if c.In.Title == "inbox" {
		return Created{}, ErrTitleReserved
	}
	todo, err := s.db.Insert(c, c.In.Title, c.Ext().MustUser().Name)
	return Created{Location: fmt.Sprintf("/todos/%d", todo.ID), Todo: todo}, err
}

// ---- get

func (s *Service) Get(c *app.Ctx[TodoID]) (Todo, error) {
	return s.db.Get(c, c.In.ID)
}

// ---- archive

var ErrAlreadyArchived = gowuwu.Conflict("already_archived", "already archived")

func (s *Service) Archive(c *app.Ctx[TodoID]) (Todo, error) {
	todo, err := s.db.Get(c, c.In.ID)
	if err != nil {
		return Todo{}, err
	}
	if todo.Archived {
		return Todo{}, ErrAlreadyArchived
	}
	return s.db.Archive(c, todo.ID)
}

// list e delete seguono lo stesso schema
```

- Per capire o cambiare `Create` basta guardare la sua parte del file, più la sua riga nell'interfaccia.
- Nel codice non servono prefissi: si scrive semplicemente `NewTodo`.
- Se il file diventa troppo lungo, si può dividere per comando nello stesso package. Per esempio, `create.go` contiene **input, output, errori e codice** di `Create`. Non si divide mai per tipo, con un file per gli input e uno per gli errori. L'interfaccia resta in `todos.go`, perché in Go si scrive tutta in un punto.

> **@akiidjk:** un package per dominio (`todos`, `users`), e dentro **un file per comando come default**, non solo quando il file diventa troppo lungo. Un solo `todos.go` con tutto rischia di diventare enorme.
>
> ```txt
> todos/
>   todos.go         interfaccia TodoCommands, Service, New, e quello che usano più comandi (Todo, TodoID, ErrTodoNotFound)
>   create.go        input, output, errori e implementazione di Create
>   archive.go       lo stesso per Archive
>   create_test.go   i test accanto al comando
>   db.go            le query, se non stanno in un pacchetto a parte
> ```
>
> - Un file per comando, con tutto quello che serve a quel comando: per cambiarlo si apre un file solo.
> - I comandi banali, come `Get` che è una riga senza tipi suoi, restano in `todos.go`.
> - Mai un file per tipo, cioè uno per gli input e uno per gli errori.
> - Quello che usano più comandi sta in `todos.go`. Quando un tipo smette di essere condiviso, si sposta nel file del suo comando.

> **@orls0xF:** d'accordo, un package per dominio va bene. Però è una scelta di chi scrive e organizza l'app: **il framework non impone niente e non mette limiti su package e file**. Nel documento resta quindi solo un consiglio.

`main.go`:

```go
a := gowuwu.NewApp[app.App](
	web.Config{Addr: ":8080"},
	auth.Config{FindUser: db.FindUser},
)
a.Bind[todos.TodoCommands](todos.New(db)) // chi implementa i comandi

t := a.Branch().Path("/todos")
t.Add(todos.TodoCommands.List).Get("").CLI()
t.Add(todos.TodoCommands.Create).Post("").SignedIn().CLI()
t.Add(todos.TodoCommands.Get).Get("/{id}").CLI()
t.Add(todos.TodoCommands.Archive).Post("/{id}/archive")
t.Add(todos.TodoCommands.Delete).Delete("/{id}").CLI()

a.Run()
```

- `Bind` dice quale valore implementa l'interfaccia. Se manca un metodo o una firma è sbagliata, **non compila**.
- `Add` registra un comando. Non lo espone: lo fanno `.Post`, `.CLI` e gli altri canali.
- Nell'interfaccia ci sono solo comandi, e vanno aggiunti tutti con `Add`, anche quelli senza canali. **Se ne dimentichi uno, l'app non parte.**
- Se manca un `Bind`, l'app non parte e `Handler()` restituisce un errore. Non serve però per generare OpenAPI.
- Le interfacce dei comandi si chiamano `TodoCommands`, `UserCommands` e così via, così si capisce cosa sono.
- Il nome pubblico viene dall'interfaccia, senza `Commands`, e dal metodo: `TodoCommands.Create` diventa `todo.create`. Sulla CLI è `todoapp todo create`.

> **@akiidjk:** le interfacce mi piacciono: sono più ordinate, e si vede subito cosa offre un package. Accetto anche le regole che ne derivano:
>
> - ogni metodo dell'interfaccia va aggiunto con `Add`;
> - anche un comando piccolo ha un'interfaccia;
> - le interfacce generiche si rifiutano;
> - un'interfaccia incorporata dà comandi diversi;
> - ogni interfaccia ha una sola implementazione per app.
>
> Per il nome pubblico preferisco `todo.create`, ricavato dall'interfaccia. Questo resta il default, e si può cambiare con un override, per esempio `.Name("...")`. L'override serve anche a tenere fermo il nome pubblico quando si rinomina un metodo.

> **@orls0xF:** non sono sicuro che `Bind` serva. Si potrebbe creare `todo` fuori e usarlo quando si aggiungono i comandi:
>
> ```go
> // in todos.go: restituisce l'interfaccia. Se manca un metodo, non compila
> func New(db *DB) TodoCommands { return &Service{db} }
>
> // in main.go
> todo := todos.New(db)
> t.Add(todo.Create).Post("").SignedIn().CLI()
>
> // Call e Command non cambiano
> a.Call(ctx, todos.TodoCommands.Create, todos.NewTodo{Title: "Milk"})
> ```
>
> L'ho provato su una copia del prototipo, e funzionano anche `auth` con i suoi comandi, OpenAPI e le implementazioni che cambiano un solo comando.
>
> - **Pro:** c'è un concetto in meno, il codice è normale Go e non si può più dimenticare `Bind`. Si possono anche usare due istanze in due rami, con `.Name(...)` per dare nomi diversi ai comandi e `Call` fatta dal ramo giusto.
> - **Contro:** **il framework non si accorge più se dimentichi un comando.** Da `todo.Create` ricava il nome dell'interfaccia, ma non i suoi metodi. Un comando dimenticato non è esposto, e `Call` restituisce un errore.
> - `todo` deve avere come tipo l'interfaccia. Con `*Service` l'app non parte. Con una struct come `cached` serve `var todo todos.TodoCommands = cached{...}`. Il nome che dà Go non distingue questa struct da un'interfaccia, quindi nella prova `Add` accetta solo tipi che finiscono in `Commands`. Non si accorge però di una struct con un nome così.
> - Una funzione che aggiunge comandi deve ricevere `todo`, per esempio `a.Use(addTodos(todo))`. Anche per generare OpenAPI serve un'istanza, ma non un DB aperto, se `New` non lo usa.
>
> Per mantenere il controllo si può scrivere `t.Add(todos.TodoCommands.Create, todo)`. È più lungo e va ripetuto per ogni comando. Anche qui `todo` deve avere come tipo l'interfaccia, altrimenti non compila. Ho provato solo l'avvio.
>
> Per te il controllo sui comandi dimenticati vale un `Bind` in più?

> **@akiidjk:** no, togliamo `Bind` e usiamo `t.Add(todo.Create)`. Il controllo sui comandi dimenticati non deve stare per forza nel framework:
>
> - una regola custom del linter (`go/analysis`) può controllare che ogni metodo di un'interfaccia `...Commands` venga aggiunto;
> - in alternativa, o in aggiunta, un controllo da usare nei test, per esempio `gowuwu.CheckAll[todos.TodoCommands](t, app)`, che fallisce se manca un metodo. Non richiede niente oltre a `go test`.

### Chiamare un comando

```go
created, err := a.Call(ctx, todos.TodoCommands.Create, todos.NewTodo{Title: "Milk"})
// created.Title, created.Location
```

- Input e output sono tipizzati. Con un input sbagliato non compila.
- Regole e validazione valgono sempre. Chiamare a mano un metodo dell'implementazione, invece, le salta.
- Chi chiama importa `todos`, ma non gli serve l'istanza di `Service`. `todos` importa `app`, mai il contrario, quindi qui non c'è un import ciclico. Come sempre in Go, invece, due package come `todos` e `users` non possono importarsi a vicenda.
- `Call` restituisce l'errore originale.
- Un comando non può chiamare un altro comando.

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
type cached struct{ todos.TodoCommands }

func (t cached) Get(c *app.Ctx[todos.TodoID]) (todos.Todo, error) {
	// cache, poi t.TodoCommands.Get(c)
}

a.Bind[todos.TodoCommands](cached{todos.New(db)})
```

### L'input

I tag dicono da dove arriva ogni campo su HTTP:

| Campo | Da dove arriva |
| --- | --- |
| con un tag `path`, `query`, `header`, `cookie` o `body` | da lì |
| senza tag, con lo stesso nome di un `{parametro}` del path | path |
| gli altri, con GET e DELETE | query |
| gli altri, con POST, PUT e PATCH | body, JSON o form |

Su CLI e MCP gli stessi campi diventano opzioni e parametri. Per le regole, `header` e `cookie` funzionano in modo diverso (sezione 6).

```go
type NewTodo struct {
	Title string `validate:"required,max=100"`
}

func (in *NewTodo) InTransform(ctx context.Context) error {
	in.Title = strings.TrimSpace(in.Title)
	return nil
}
```

`InTransform` è facoltativo e prepara i dati. Poi si controllano i tag `validate`, quelli di `go-playground/validator`. Alla fine gira `Validate`, anche lui facoltativo, per le regole che legano più campi. Se l'input non è valido, l'errore elenca i campi sbagliati.

> **@orls0xF:** per me è più chiaro se i tag di un canale iniziano con il suo nome. Si capisce subito chi li usa, e vanno bene con i metodi `HTTP()` e `CLI()`:
>
> ```go
> type Search struct {
> 	Page int `http:"query=page"` // su CLI e MCP resta un normale valore
> }
>
> type Created struct {
> 	Status   int    `http:"status=201"`
> 	Location string `http:"header=Location"`
> 	Todo     `result:"*"`
> }
> ```
>
> - Quello che vale per tutti i canali non ha un prefisso, come `validate` e `result`.
> - Ogni tag contiene **una cosa sola**, e `default:"text/csv"` resta separato. Così non inventiamo un mini linguaggio.
> - Se un comando ha una rotta HTTP, un errore come `http:"qurey=page"` nel suo input può bloccare l'avvio. Oggi `qurey:"page"` viene ignorato. Gli altri canali dovrebbero controllare allo stesso modo i loro tag.
> - Contro: i tag sono più lunghi, e Go controlla quello che c'è tra virgolette solo all'avvio.
>
> **Nelle regole, lo stesso campo può avere un tag per ogni canale:**
>
> ```go
> type Credentials struct {
> 	Token string `http:"header=Authorization" cli:"flag=authorization" mcp:"header=Authorization"`
> }
> ```
>
> - Se un campo di una regola ha `header`, `cookie` o `flag` nel tag di un canale, **non arriva mai dal normale input del comando**. Ogni canale legge solo il suo tag. Se non c'è, il campo resta vuoto. `path` e `query` funzionano come adesso.
> - Così un token scelto dal modello su MCP o scritto in un messaggio non vale come login. Se invece `http:"header=..."` fosse un normale valore per gli altri canali, **il login si potrebbe falsificare**: l'ho provato su MCP e su una coda.
> - I tag sono solo testo, quindi `auth` non importa nessun canale.
> - Contro: il tag va ripetuto per ogni canale. Se ne manca uno, quel canale non può fare il login: è scomodo, ma sicuro.
>
> `auth` non può conoscere un canale custom, come `queue`. Per un token, al canale non basta più impostare `Header`, come nella sezione 6. **Serve anche una regola dell'app, che conosce tutti e due**, come per la chat:
>
> ```go
> type QueueLogin struct {
> 	Token string `queue:"header=Authorization"`
> }
>
> func fromQueue(c *gowuwu.Ctx[QueueLogin], next gowuwu.Next) error {
> 	if c.In.Token == "" {
> 		return next(c)
> 	}
> 	u, err := findUser(c, c.In.Token)
> 	if err != nil {
> 		return err
> 	}
> 	return next(auth.WithUser(c, u))
> }
>
> a.Wrap(fromQueue) // prima di .SignedIn()
> ```
>
> L'ho provato su copie del prototipo. Con un tag per ogni canale del test, coda compresa, passano tutti i test. Funziona anche `fromQueue`, con `auth` che non conosce la coda. Il blocco di `qurey` e un'app con la sola CLI, che non mostra cookie e header dell'output, li ho provati in una copia con un altro tag nelle regole. **Non ho provato** i cookie nelle regole né un'opzione della CLI con un nome diverso dall'header, come `cli:"flag=token"`. Il prototipo va adattato perché ogni canale usi il nome scritto nel suo tag.
>
> Ti piace? Se sì, restano due cose da decidere:
>
> 1. **I tag dei canali custom negli output.** Nella prova il core riconosce status e header nei tag `http`, così gli altri canali non li mostrano. Non riconosce però `topic:"key"`: con `result:"*"` l'app non parte, mentre senza il campo finisce nel risultato. Serve un modo per riconoscere questi tag anche se il canale non è installato. Fino ad allora li userei solo per i canali ufficiali.
> 2. **Lo status.** Hai scritto che non è un dettaglio di `web`, parlando degli errori. Io userei `http:"status=201"` per i successi e lascerei nel core lo status degli errori, come in `NewError(402, ...)`. Ti va bene?

> **@akiidjk:** sì, soprattutto per la sicurezza e il blocco di `qurey`.
>
> - Risultato: `result:"*"`.
> - Status: ok, `http:"status=201"` per i successi e `NewError(402, ...)` nel core per gli errori.
> - Tag custom: `nome:"tipo=valore"` è sempre di un canale e non va nel risultato. I tag generali non usano `=`. Da provare.

## 2. Errori

### Definire un errore

Qui gli errori sono insieme solo per mostrare le varie forme. Nel codice, ognuno sta vicino al comando che lo usa, oppure in alto se lo usano più comandi.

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

> **@akiidjk:** lo status sta nel core, con `NewError(402, ...)`. Lo status HTTP è un'astrazione sul risultato del comando, non un dettaglio di `web`. Gli altri canali lo traducono a modo loro, per esempio in un exit code sulla CLI o in un errore del tool su MCP.

Un errore con dei dati è una struct. `Unwrap` dice quale errore è, e i suoi campi vanno nella risposta:

```go
var ErrTooManyTodos = gowuwu.Limited("too_many_todos", "too many todos")

type TooManyTodos struct{ Max int }

func (TooManyTodos) Error() string { return ErrTooManyTodos.Error() }
func (TooManyTodos) Unwrap() error { return ErrTooManyTodos }
```

### Dichiarare gli errori di un comando: da decidere

Qualunque sia la sintassi:

- Gli errori appartengono al **comando** e non richiedono codice scritto solo per elencarli.
- OpenAPI ha un enum preciso dei codici, che in TypeScript diventa una union di stringhe.
- Chi registra un comando non deve conoscere i suoi errori.

Go non può ricavare gli errori leggendo il codice di una funzione, quindi da qualche parte vanno scritti. Finché non si sceglie dove, questi obiettivi non sono ancora risolti con il normale `error` degli altri esempi.

> **@akiidjk:** è la domanda più importante, e va approfondita. Mi piace anche la sintassi con `Err2`, ma resta il problema del compilatore (sezione 7).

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

È una proposta, **non una scelta già fatta**. Se la si sceglie, vale anche per definire gli errori, così resta un modo solo.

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
- Rinominare la struct cambia anche il codice. Per tenerlo uguale si usa `code:"..."`.

> **@akiidjk:** il codice si ricava dal nome. Funziona però solo se un errore è un tipo, come in questa sintassi. Con `var ErrTodoNotFound = gowuwu.NotFound(...)`, il nome della variabile non si legge a runtime, quindi il codice va scritto a mano.

**Un errore con dei dati segue le regole degli output:** i campi senza tag vanno nel body, gli altri negli header.

```go
type TooManyTodos struct {
	gowuwu.Limited[TooManyTodos]     // 429
	RetryAfter int `header:"Retry-After"`
	Max        int // nel body: "max": 500
}

return Created{}, TooManyTodos{Max: 500, RetryAfter: 60}
```

> **@akiidjk:** sì agli errori con header, come `Retry-After`.

#### Dichiarare gli errori nella firma

Gli errori si scrivono **direttamente nella firma**:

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
func (s *Service) Archive(c *app.Ctx[TodoID]) (Todo, ArchiveErrors) {
	todo, err := s.db.Get(c, c.In.ID)
	if err != nil {
		return Todo{}, err
	}
	if todo.Archived {
		return Todo{}, AlreadyArchived{}
	}
	return s.db.Archive(c, todo.ID)
}
```

- Un `error` qualsiasi si può restituire così com'è. Chi chiama può usare `errors.Is(err, todos.TodoNotFound{})` e, per leggere i dati, `errors.AsType[todos.TooManyTodos](err)`.
- **Non compilano:** un semplice `error` nella firma passata ad `Add`, un tipo che non è un errore dentro `Err2` e un'implementazione con errori diversi da quelli dell'interfaccia. Anche l'ordine deve essere lo stesso; un alias evita di riscriverlo.
- **Bloccano l'avvio:** un nome sbagliato tra `[]`, uno status mancante, un codice non valido e due errori diversi con lo stesso codice nello stesso comando.
- Gli errori delle regole, come quello di `.SignedIn()`, e quelli di validazione si aggiungono da soli.

Go non può controllare quali errori restituisce davvero il codice. Per questo **i canali mostrano solo gli errori dichiarati** e quelli del framework. Se un comando ne restituisce un altro, il client riceve un 500 generico e il log dice quale manca.

> **@akiidjk:** confermo: un errore non dichiarato diventa un 500, e il log dice quale manca. Vale con qualunque sintassi.

#### Pro e contro

| Pro | Contro |
| --- | --- |
| tutto quello che dà un comando è nella firma | la firma è più lunga, e si scrive nell'interfaccia e nell'implementazione |
| nessun codice scritto solo per elencare gli errori | il numero in `Err2` ed `Err3` cambia con gli errori, fino a un massimo di 8 |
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

- Vale per ogni struct, quindi anche per una normale `Todo`: non ha tag, perciò è tutta body.
- `body:"*"` serve quando il body è una lista, un numero o dei byte. Non si usa `body:""`, perché sull'input vuol già dire "questo campo arriva dal body".
- Uno status fuori dal tag diventa un 500. Il comando però è già stato eseguito, quindi va trovato nei test.
- Bloccano l'avvio: un cookie senza tag, `body:"*"` insieme ad altri campi del body, due campi del body con lo stesso nome, e un output con dei tag che ha un JSON tutto suo, anche perché incorpora un tipo come `time.Time`.
- Se l'output e il tipo incorporato hanno entrambi `Status`, nel body resta quello del tipo incorporato. Nel codice, `out.Status` è lo status HTTP e `out.Order.Status` è l'altro.
- Se dimentichi `header:"Location"`, il campo finisce nel body. Si vede in OpenAPI, ma l'app parte.

> **@akiidjk:** io renderei il body esplicito, con un campo `Body` come in `IDEADX.md`. Con «i campi senza tag sono il body», un tag dimenticato può portare nel body un valore che non si voleva mandare, per esempio un token. Con `Body` esplicito, `body:"*"` non serve più, e un campo senza tag fuori da `Body` potrebbe bloccare l'avvio.
>
> Uno status fuori dal tag: sempre 500, anche in sviluppo.

> **@orls0xF:** giusto voler bloccare un tag dimenticato, ma un campo che deve chiamarsi proprio `Body` non mi convince:
>
> - **il framework lo riconosce dal nome**, mentre status e header si riconoscono dal tag;
> - **il nome viene da HTTP**, ma quel valore è il risultato del comando e lo usano anche CLI e MCP;
> - **`Body` può già essere un campo normale.** Per esempio, in `Comment{Author, Body}` diventerebbe tutta la risposta, oppure `Author`, senza tag, bloccherebbe l'avvio.
>
> Si può usare il tag `body:"*"`, che c'è già, su **un solo campo con qualsiasi nome**. Può essere anche un tipo incorporato:
>
> ```go
> type Created struct {
> 	Status   int    `status:"201"`
> 	Location string `header:"Location"`
> 	Todo     `body:"*"` // anche con 20 campi, un solo tag. Si scrive ancora created.Title
> }
>
> type Page struct {
> 	Link  string `header:"Link"`
> 	Todos []Todo `body:"*"`
> }
> ```
>
> La regola è: **o nessun campo ha questi tag, o ce li hanno tutti**.
>
> - Senza tag, come in `Todo` o `Comment`, tutta la struct è il risultato.
> - Se almeno un campo ha `status`, `header` o `body:"*"`, un campo senza uno di questi tag **blocca l'avvio**. Così un token senza tag accanto a `body:"*"` non finisce nella risposta.
> - Se nessun campo ha un tag, il framework non può accorgersi che ne manca uno. Per esempio, `struct{ Token string; Todo }` va tutta nella risposta. Con `Body`, invece, `struct{ Token string; Body Todo }` bloccherebbe l'avvio. Una struct con il solo `Token` passa in tutti e due i casi.
> - Un tipo con un JSON tutto suo, come `time.Time`, non si può incorporare così: serve un campo con un nome.
>
> Il tag si chiama ancora `body`, come `status` e `header`, ma i campi hanno il nome che vuoi e gli altri canali ricevono lo stesso valore. Se non vogliamo parole di HTTP per il risultato, il tag si può chiamare per esempio `result:"*"`. È il nome che preferisco con i tag per canale (sezione 1), perché il risultato vale per tutti.
>
> Agli errori con dati non si applica: il loro body è già quello dell'errore.
>
> L'ho provato su una copia del prototipo. Nell'esempio sono bastati due tag, in `Created` e `Saved`, e tutti i test passano. Ti va bene al posto di `Body`? E il tag lo chiameresti `body` o `result`?

> **@akiidjk:** sì, il tag è molto meglio: mi ero espresso male, volevo solo che un campo dimenticato non finisse nella risposta. La regola "o nessun campo ha tag, o ce l'hanno tutti" copre questo caso. Per il nome del tag vedi la proposta dei tag per canale (sezione 1).

**Un canale riceve solo il body.** Status, header e cookie li riceve solo se li chiede, come fa `web`. Così un canale nuovo non mostra per sbaglio il cookie del login.

> **@akiidjk:** sì, è una regola generale per tutti i canali.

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

> **@akiidjk:**
>
> - La conferma va nel metodo `CLI()` dell'input, come qui, e non nella catena.
> - D'accordo sui controlli di sicurezza: il metodo del canale prepara solo i dati, i controlli vanno in una regola o nel comando. L'esempio del webhook in `IDEADX.md`, che verifica la firma in `HTTP()`, va cambiato.
> - Voglio anche i metodi sull'output: `HTTP(*web.Response)`, `CLI(*cli.Output)` e `MCP(*mcp.Result)`, con le tre regole di `IDEADX.md` (sezione 8).

## 5. Una sola `App`

`app.Branch()` crea **un ramo: un'altra `App` sotto questa**, con gli stessi metodi:

```go
a := gowuwu.NewApp[app.App](...)
a.Use(ops.Log) // vale per tutta l'app

admin := a.Branch().Path("/admin").SignedIn() // vale solo qui sotto
admin.Add(users.UserCommands.Ban).Post("/ban")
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

HTTP è un'estensione come le altre. Per usarlo si aggiunge `web.Routes[App]`.

> **@akiidjk:** `Branch` va bene, ma non è «un'altra `App` sotto questa». Per me un'applicazione riceve un input e restituisce un output. In gowuwu questo lo fa il comando, e un ramo non lo fa: non si avvia, non ha una configurazione sua e da solo non riceve niente. Qui invece la parola `App` copre quattro cose diverse:
>
> | Significato | Esempio | È un'applicazione? |
> | --- | --- | --- |
> | il programma, che ha la configurazione e avvia i canali | la radice, `gowuwu.NewApp[App](...)` | sì |
> | un nodo dell'albero, dove si aggiungono comandi e regole | `a.Branch().Path("/admin")` | no |
> | l'insieme dei metodi disponibili | `type App struct { ... }` | no, è un tipo |
> | quello che serve a un'estensione | `health.App`, `auth.App` | no, è una dipendenza |
>
> Radice e ramo devono comunque essere lo stesso tipo. Lo impone Go: i metodi della catena restituiscono `*App`, quindi un ramo che vuole `.Path` e `.SignedIn` deve essere un `*App`. La confusione si toglie con i nomi:
>
> - **Il tipo da incorporare resta `gowuwu.Core[App]`**, come in questa proposta. Ogni riga della struct dice di chi sono i metodi: `Core` quelli del core, `web.Routes` quelli di `web`.
> - **`App` resta solo il nome della struct dell'utente**, perché la radice è davvero la sua applicazione. `gowuwu.App` è l'app già pronta con solo il core, e non va in conflitto con `Core`.
> - **`Branch()` restituisce un ramo della stessa app.** Ha gli stessi metodi perché in Go è lo stesso tipo, ma non è un'altra applicazione.
> - **Le estensioni dichiarano le loro dipendenze con `Needs`**, non con `App` (sezione 6). Vale per `health` e per `auth`.
> - **`Run`, `Handler` e `Config` su un ramo** compilano, perché il tipo è lo stesso, ma non hanno senso. Cosa succede è in `OPEN_QUESTIONS.md`.
>
> `Group` andrebbe bene quanto `Branch` (sezione 8, punto 10).

## 6. Estensioni

**Un'estensione è una funzione che riceve un'`App`. Può fare tutto quello che fai tu.** Se le basta il core, riceve `*gowuwu.App` e non dipende da nessun canale:

```go
func Log(a *gowuwu.App) {
	a.Wrap(func(c *gowuwu.Ctx[gowuwu.NoInput], next gowuwu.Next) error {
		start := time.Now()
		err := next(c)
		slog.Info("call", "channel", c.Channel(), "took", time.Since(start), "err", err)
		return err
	})
}

a.Use(Log)                        // tutta l'app, su ogni canale
admin.Use(Log)                    // solo admin e quello che sta sotto
admin.Add(users.UserCommands.Ban).Use(Log) // solo un comando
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
| creare un'`App` sotto questa | `Branch` |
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

> **@akiidjk:** facciamo convivere le due forme di regola:
>
> - `a.Wrap(func(c *gowuwu.Ctx[In], next), errori...)` per i casi comuni;
> - `Each` + `cmd.Wrap` di `IDEADX.md` per le estensioni che devono guardare il comando prima di decidere.

> **@orls0xF:** a che serve la seconda forma, se esistono già le estensioni? Un'estensione può già usare `a.Wrap`, anche su un solo comando con `.Use(ext)`. Vorrei un modo solo.
>
> Negli esempi di `IDEADX.md`, `cmd.Wrap` serve per log, tracing e `auth`:
>
> - per `auth` basta `a.Wrap`, come in questo documento;
> - anche per log e tracing basta `a.Wrap`, se una regola può leggere il nome del comando. Nel prototipo ora non può, ma si può aggiungere.
>
> `Each` + `cmd.Wrap` resta utile in un caso: quando l'estensione sceglie da sola i comandi **prima dell'avvio**, per esempio tutti quelli su MCP. Con `a.Wrap` e un `if`, in OpenAPI l'input e gli errori della regola finirebbero su tutti i comandi dove vale.
>
> Se questo caso ci serve, `cmd.Wrap` può usare **la stessa forma di `a.Wrap`**, con input ed errori:
>
> ```go
> a.Each(func(cmd *gowuwu.Command) error {
> 	if _, ok := cmd.Exposed("mcp"); ok {
> 		cmd.Wrap(needsReason, ErrNeedsReason) // la stessa funzione che si passa ad a.Wrap
> 	}
> 	return nil
> })
> ```
>
> L'ho provato su una copia del prototipo, con la sintassi alternativa degli errori. Su HTTP funzionano header ed errore, e in OpenAPI li ha solo il comando scelto. **I campi da path e query invece non funzionano ancora:** `web` decide da dove arrivano prima che `Each` aggiunga la regola. Dovrebbe farlo dopo tutti gli `Each`, ma non l'ho provato.
>
> Ti serve questo caso? Se sì, va bene usare la stessa forma? Se no, possiamo togliere `cmd.Wrap`.

> **@akiidjk:** sì, il caso serve: "tutti i comandi esposti su MCP chiedono una motivazione" è realistico, e con `a.Wrap` più un `if` OpenAPI sarebbe sbagliato. Va bene la stessa forma. Così è **una sola regola, con la stessa firma**, e cambia solo chi la attacca:
>
> - `a.Wrap(regola, errori...)`: la attacca l'utente, su un ramo o su un comando. Anche `.SignedIn()` può chiamarla direttamente, senza segno e senza `Each`;
> - `cmd.Wrap(regola, errori...)`: la attacca un'estensione dentro `Each`, quando sceglie lei i comandi.
>
> Ne vengono due cose:
>
> - **il nome del comando va nel `Ctx`**, per esempio `c.Command()`, così log e tracing bastano con `a.Wrap`;
> - **i canali calcolano binding e OpenAPI dopo tutti gli `Each`**, così path e query funzionano anche con le regole aggiunte da `cmd.Wrap`. L'ho aggiunto al lifecycle in `OPEN_QUESTIONS.md`.

Anche la propria app si divide così, senza un altro concetto:

```go
func addTodos(a *app.App) {
	a.Add(todos.TodoCommands.List).CLI()
	a.Add(todos.TodoCommands.Create).SignedIn().CLI()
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

> **@akiidjk:** va bene che un'estensione dichiari così le sue dipendenze, ma la struct non si chiama `App`, perché crea confusione con l'`App` dell'utente (sezione 5). Si chiama `Needs`:
>
> ```go
> type Needs struct {
> 	gowuwu.Core[Needs]
> 	web.Routes[Needs] // serve HTTP
> }
>
> func Check(a *Needs) { a.Handle("GET /health", handler) }
> ```
>
> Per le dipendenze facoltative va bene la funzione separata (sezione 8, punto 3).

### Aggiungere anche dei metodi

Per aggiungere un metodo alla catena, come `.SignedIn()`, o a `c.Ext()`, come `MustUser()`, serve una struct che contiene `gowuwu.Ext[S]`. L'utente la aggiunge alla sua `App` con una riga, perché in Go i metodi devono esistere quando il programma viene compilato.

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

// L'input della regola
type Credentials struct {
	Token string `header:"Authorization"`
}

// I metodi

type Auth[S any] struct{ gowuwu.Ext[S] }

// Nella catena: .SignedIn()
func (a *Auth[S]) SignedIn() *S {
	return a.Wrap(func(c *gowuwu.Ctx[Credentials], next gowuwu.Next) error {
		if _, err := user.Get(c); err == nil {
			return next(c) // l'utente è già stato trovato, per esempio da una regola dell'app
		}
		if c.In.Token == "" {
			return ErrSignIn
		}
		u, err := c.Config[Config]().FindUser(c, c.In.Token)
		if err != nil {
			return err
		}
		return next(user.With(c, u))
	}, ErrSignIn) // va anche in OpenAPI
}

// Nei comandi: c.Ext().MustUser()
func (a Auth[S]) MustUser() User { return user.Must(a.Ctx()) }

// Per le regole dell'app e per i test
func WithUser(ctx context.Context, u User) context.Context { return user.With(ctx, u) }

// Lo impostano SignedIn o WithUser.
var user = gowuwu.NewValue(func(*gowuwu.Call) (User, error) { return User{}, ErrSignIn })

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
	SignIn(c *Ctx[Login]) (Token, error)
	Me(c *Ctx[gowuwu.NoInput]) (User, error)
}
```

L'estensione aggiunge i comandi e le loro regole. **I canali li sceglie chi la usa:**

```go
a.Command(auth.SessionCommands.SignIn).CLI()              // solo CLI
a.Command(auth.SessionCommands.Me).Get("/session").CLI()  // HTTP e CLI
```

Finché non li colleghi, questi comandi non sono esposti. Si possono però già chiamare dal codice, con le loro regole: `a.Call(ctx, auth.SessionCommands.Me, nil)`.

> **@akiidjk:** sì, un'estensione può aggiungere comandi, e i canali li sceglie chi la usa.

`Login`, `Token` e l'implementazione `session` si scrivono come in qualsiasi app. Il codice completo, con la sintassi alternativa degli errori, è in `prototypes/orlando/example/auth/auth.go`.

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

> **@akiidjk:** al posto di `Link` preferisco `cmd.Expose`, come in `IDEADX.md`. Per il resto va bene la `Request` di questa proposta:
>
> - `Prepare` è più chiaro di `Hook`, il nome di `IDEADX.md` per la stessa cosa. È la funzione che il framework chiama con l'input già letto, prima di `InTransform`. Il canale la usa per chiamare il suo metodo sull'input, come `Topic(*Message)`.
> - Servono anche le altre parti:
>   - `Confirm`, per la conferma nel metodo `CLI()` (sezione 4);
>   - `Header` e `Cookie`, per gli input delle regole;
>   - `Details`, per i canali che chiedono l'output intero.

> **@orls0xF:** ok per `Request`. Con `cmd.Expose` intendi solo cambiare il nome di `Link`, oppure usare tutto il meccanismo di `IDEADX.md`?
>
> - **Solo il nome:** si scrive `t.Expose("topic", name)` al posto di `t.Link("topic", name)`, e il resto dell'esempio non cambia. Andrebbe rinominato anche `Links`.
> - **Tutto il meccanismo:** il metodo della catena usa `SetCommand`. Poi `Setup` usa `Each` e `Find` per chiamare `cmd.Expose`, e `Start` usa `cmd.Exposed` e `cmd.Run`. Così anche un canale semplice richiede più codice.
>
> Se intendi tutto il meccanismo, cosa permette di fare in più?

> **@akiidjk:** solo il nome, con il tuo meccanismo. Il segno con `SetCommand` + `Each` permette solo che il collegamento lo faccia qualcuno diverso dal metodo della catena. Questo caso è già coperto da `cmd.Expose`, che i canali ufficiali usano nei casi avanzati. Lo schema diventa lo stesso delle regole:
>
> | | dalla catena (decide l'utente) | da `Each` (decide l'estensione) |
> |---|---|---|
> | Regole | `a.Wrap(...)` | `cmd.Wrap(...)` |
> | Canali | `t.Expose("topic", n)` | `cmd.Expose("topic", n)` |
>
> `Links` lo rinominerei in `Exposed`, cioè `a.Exposed("topic")`, come `cmd.Exposed`.

### Le regole hanno un input, come i comandi

Una regola riceve lo stesso `Ctx[In]` di un comando. Usa **gli stessi tag, lo stesso `InTransform`, la stessa validazione e gli stessi metodi per canale**:

```go
type Tenant struct {
	Tenant string `header:"X-Tenant" validate:"required,max=20"`
}

func (t *Tenant) InTransform(context.Context) error {
	t.Tenant = strings.ToLower(strings.TrimSpace(t.Tenant))
	return nil
}

a.Wrap(func(c *gowuwu.Ctx[Tenant], next gowuwu.Next) error {
	slog.Info("call", "tenant", c.In.Tenant)
	return next(c)
})
```

Una regola senza input usa `gowuwu.NoInput`, come un comando. Se usa i metodi delle estensioni, riceve `*app.Ctx[In]` e può chiamare `c.Ext()`.

**L'estensione dice cosa le serve, e il canale sa come leggerlo. Nessuno dei due conosce l'altro.**

| | `header` e `cookie` di una regola | gli altri campi |
| --- | --- | --- |
| HTTP | header e cookie della richiesta | path, query o body, come nei comandi |
| CLI | `--authorization ada` | un'opzione o un argomento, come nei comandi |
| MCP | via HTTP, l'header della richiesta. I cookie non ci sono ancora. Via stdio sono vuoti | un parametro del tool |
| Canale custom | quello che mette in `Request.Header` e `Request.Cookie` | come l'input del comando |
| `a.Call` | `gowuwu.WithInput(ctx, auth.Credentials{Token: "ada"})`. In un handler aggiunto con `Handle` si leggono dalla richiesta | se il campo c'è anche nel comando, il suo valore. Altrimenti `WithInput` |

**Sicurezza:**

- **`header` e `cookie` di una regola arrivano solo dal canale.** Non si possono mettere nel body, in un messaggio o tra i parametri scelti dal modello. Se il canale non li dà, sono vuoti, quindi `.SignedIn()` blocca il comando.
- **Se una regola e un comando hanno lo stesso campo, partono dallo stesso valore**, anche con `WithInput`. Una regola non può ricevere `OrgID: 1` mentre il comando riceve `OrgID: 2`. Se usano un tipo o una sorgente diversi, l'app non parte. `InTransform` può però cambiare uno dei due: non va usato sui campi che decidono i permessi.
- **Ogni regola legge il suo input quando tocca a lei**, prima dell'input del comando. Senza login, un JSON sbagliato dà 401, non 400. Vale se `.SignedIn()` è la prima regola che può bloccare la chiamata.
- Per questo `Token` non ha `validate:"required"`: senza token la risposta sarebbe 400, non 401.

> **@akiidjk:** va bene tutto. In `IDEADX.md` c'erano `c.Meta` e `--meta`, ma erano solo header. Con gli input delle regole non servono più: un header è un campo con il tag `header`, e sulla CLI diventa un'opzione come le altre, per esempio `--authorization`.

Anche un campo del path può servire solo alla regola:

```go
type Org struct {
	OrgID int `path:"orgID" validate:"required"`
}

func member(c *app.Ctx[Org], next gowuwu.Next) error {
	if !isMember(c, c.In.OrgID, c.Ext().MustUser()) {
		return ErrNotAMember
	}
	return next(c)
}

o := a.Branch().Path("/orgs/{orgID}").SignedIn().Wrap(member, ErrNotAMember)
o.Add(orgs.OrgCommands.Members).Get("/members") // Members non ha bisogno di OrgID
```

Gli input delle regole finiscono **da soli** in OpenAPI, nelle opzioni della CLI e, tranne `header` e `cookie`, nei parametri di MCP. In OpenAPI, `Authorization` diventa un `securityScheme`, perché OpenAPI lo ignora se è un normale parametro header.

#### Un canale custom

Se i suoi messaggi hanno degli header, basta questa riga. `.SignedIn()` funziona senza cambiare `auth` e senza altro codice nell'app:

```go
req := link.JSON(msg.Data)
req.Header = msg.Headers.Get
err := link.Run(ctx, req, nil)
```

**Alcuni canali non hanno un token, ma sanno già chi è l'utente**, come una chat. Non devono far finta che sia un header, perché su un altro canale chiunque potrebbe inviare lo stesso header. Il canale mette quindi il suo dato nel normale `context` di Go, con una chiave privata, e offre una funzione tipizzata per leggerlo. L'app, che conosce sia la chat sia `auth`, li collega con una regola:

```go
func fromChat(c *gowuwu.Ctx[gowuwu.NoInput], next gowuwu.Next) error {
	if msg, ok := chat.MessageOf(c); ok {
		return next(auth.WithUser(c, auth.User{Name: msg.From}))
	}
	return next(c)
}

a.Wrap(fromChat) // prima di .SignedIn()
```

Il canale deve mettere in `Header`, in `Cookie` e nel `context` solo dati che non arrivano dall'input. Se un dato dice già chi è l'utente, come `From`, il canale deve averlo verificato. Un token, invece, lo controlla `auth`.

#### Da sapere

- **`MustUser()` trova l'utente solo se prima c'è `.SignedIn()` o `WithUser`.** Senza nessuno dei due, il comando fallisce: non può partire con un utente vuoto. Il framework non può però controllarlo all'avvio, quindi va coperto da un test.
- Una regola sopra un handler aggiunto con `Handle` può usare solo header e cookie, perché un handler non ha un input. Se le serve altro, l'app non parte.
- `--authorization` può restare nella cronologia del terminale. Per leggere il token da un file o da una variabile d'ambiente si può usare il metodo `CLI()` dell'input. Nel prototipo `auth` non lo fa.

## 7. Cosa è stato provato

Il prototipo è in `prototypes/orlando/`. I test si lanciano con `go test ./...`, sia da `prototypes/orlando/example` sia da `prototypes/orlando/gowuwu`. **Il prototipo usa la sintassi alternativa degli errori:** `NewError`, i suoi shortcut e gli errori con `Unwrap` non ci sono. Per la validazione conosce solo `required`, `min` e `max`, e non ha ancora `Validate`. Funzionano:

- **Comandi:** `Bind`, `Add`, `Call` da un altro package e un'implementazione che cambia un solo comando. `Call` trova il comando dal contratto, senza `unsafe`.
- **Errori, con la sintassi alternativa:** struct da una riga, status, messaggio, dati e header. Anche `errors.Is`, `errors.AsType`, un errore restituito dal DB con `%w` e uno non dichiarato. Non sono stati provati un codice valido scelto con il tag `code` e un metodo `Error()` scritto a mano.
- **Errori di compilazione:** implementazione incompleta e input sbagliato. Con la sintassi alternativa, anche `error` nella firma, un tipo che non è un errore e un'implementazione con errori diversi. L'alias compila.
- **Errori all'avvio:** errori definiti male, comando dimenticato, `Bind` mancante, configurazione mancante o sconosciuta, `Command` su un comando non aggiunto ed estensione che ne richiede un'altra assente.
- **Estensioni:**
  - **Senza HTTP:** in un'app con la sola CLI funzionano `auth`, con login e utente, e `ops`. Tra le dipendenze di `auth`, `ops` e `topic` non ci sono `web` né `net/http`.
  - `auth` aggiunge metodi, regole e comandi. L'app li collega con `Command`, e la CLI non può eseguirli finché non sono collegati.
  - `ops` usa un'altra estensione e aggiunge `Init`, `Start` ed `Each`.
  - `health` dichiara di aver bisogno di HTTP. Se manca, l'app non parte.
  - Le regole valgono solo dove si usa l'estensione: tutta l'app, un'`App` sotto o un comando.
  - `Init` apre prima di `Start` e chiude alla fine.
- **Input delle regole**, in `example/rule_input_test.go`, con il vero `auth`:
  - HTTP, CLI, MCP via HTTP, un canale custom con header, una chat che sa già chi scrive e un canale che non dà niente;
  - **tentativi di falsificare il login** con un token nel body, nella query, nei parametri MCP e nel messaggio: tutti bloccati;
  - 401 prima degli errori dell'input, validazione, `InTransform`, `CLI()` e un campo del path solo nella regola;
  - `a.Call` con `WithUser`, con `WithInput` e da un handler. Se regola e comando hanno lo stesso campo, ricevono lo stesso valore;
  - OpenAPI e gli errori all'avvio: tipo o sorgente diversi, opzioni della CLI uguali, parametro del path mancante, handler senza input. Non sono stati provati i cookie nell'input di una regola.
- **Canali:**
  - **HTTP:** status, header, cookie, lista, CSV, `Handle` e `Mount`.
  - **CLI:** conferma (sì, no, `--yes` e input non valido) e logout, che non mostra il cookie.
  - **MCP:** una chiamata riuscita e una con un errore, via HTTP.
  - **Cron:** solo con `@every`.
  - **`topic`:** si avvia, riceve i messaggi e si ferma. Nel test, senza un utente, `.SignedIn()` li blocca. Non è stato provato un messaggio accettato.
- **OpenAPI:** generato senza l'implementazione di `TodoCommands`. Con `openapi-typescript` 7.4.4 e TypeScript 5.6.3 sono esatte le union di `Archive` e del login di `auth`. Anche `max` e `Retry-After` hanno il tipo giusto. Il `oneOf` non è stato provato.
- **Body:** due campi `Status` e tutti i blocchi all'avvio della sezione 3.

Gli stessi test passano con `-race`, `-trimpath`, `-ldflags=-s` e senza ottimizzazioni, su Go 1.27.4.

### Attenzione: un problema di Go con la sintassi alternativa

Su Go 1.27.4 sembra esserci un bug del compilatore. Riguarda **solo il codice generico** che trasforma in un normale `error` un tipo come `gowuwu.Err`, quando la sua lista di errori è ancora generica. Nella prova separata:

```go
func run[O any, T L](f func() (O, Err[T])) (O, error) {
	return f() // sbagliato: poi ==, errors.AsType e una type assertion possono fallire
}
```

Succede con `return f()` e con `v, err = f()` verso risultati con un nome. Funziona con `v, err := f()` seguito da `return v, err`, quindi il framework fa così. Le forme normali dei comandi funzionano, anche quando l'implementazione è generica.

Per vederlo, da `prototypes/orlando/checks/go-error-bug` si lancia `go test -v`: le righe con `ok=false` sono i casi sbagliati. Prima di scegliere la sintassi alternativa, va provato anche sulle altre versioni di Go e segnalato al progetto Go, se non lo è già.

> **@akiidjk:** il bug è un problema, perché potrebbe rallentarci. Proposta:
>
> 1. ridurlo a un esempio minimo, fuori da gowuwu;
> 2. provarlo sulle altre versioni di Go e su gotip;
> 3. cercarlo tra le issue di Go e, se non c'è, aprirne una;
> 4. intanto il framework usa la forma che funziona, e il test di `checks/go-error-bug` gira in CI, così ci accorgiamo quando il comportamento cambia.
>
> Il rischio resta per chi scrive codice generico sopra `Err`. Per decidere tra le sintassi non serve aspettare la correzione.

## 8. Da decidere o provare

1. **Come dichiarare gli errori di un comando** (sezione 2). La firma è solo una proposta.
2. **Le firme si scrivono due volte**, nell'interfaccia e nell'implementazione. Anche un comando piccolo ha bisogno di un'interfaccia.

   > **@akiidjk:** accettato, insieme alle interfacce (sezione 1).

3. **Funzioni legate a un canale facoltativo:** un'estensione non può dire "se c'è HTTP, aggiungi anche questa rotta". Può offrirla in una funzione separata, come `health.Check`, che usa solo chi la vuole.

   > **@akiidjk:** va bene così: la parte che richiede un canale sta in una funzione separata, con la sua `Needs`, e la usa solo chi la vuole.
4. **Header di risposta nelle regole:** una regola non può aggiungerli. Potrebbe avere un output, come i comandi. Bisogna decidere cosa succede se regola e comando impostano lo stesso header.

   > **@akiidjk:** secondo me la regola sta sopra il comando, quindi decide lei, come un middleware che scrive dopo `next`. Va provato nel prototipo, per capire quanto può confondere.

5. **Canali incompleti:** MCP e cron sono solo una base, e gli stream non sono stati provati. Mancano `MCP(*mcp.Request)`, i metodi `HTTP()` e `CLI()` sull'output.

   > **@akiidjk:** la lista mi sembra giusta. I metodi sull'output li voglio (sezione 4).

6. **Spegnimento:** vanno decisi tutti i passaggi e come aprire e chiudere le risorse nei test.

   > **@akiidjk:** il lifecycle va specificato come API pubblica, sia quello dell'app sia quello di una chiamata. Le domande sono in `OPEN_QUESTIONS.md`.

7. **Interfacce:** quelle generiche (`Crud[T]`) vengono rifiutate. Se `Both` incorpora `Dotted`, `Both.Run` e `Dotted.Run` sono comandi diversi. Ogni interfaccia ha una sola implementazione per app.

   > **@akiidjk:** accettato (sezione 1).

8. **Nomi delle funzioni:** il framework riconosce `todos.TodoCommands.Create` dal nome che Go dà alla funzione, un formato che Go non garantisce. Se non lo riconosce, l'app non parte. Va provato a ogni nuova versione di Go.
9. **`Location` ripete il path** scelto da chi registra. Si potrebbe ricavare da `todos.TodoCommands.Get`, ma è solo un'idea.

   > **@akiidjk:** si potrebbe fare. L'output direbbe a quale comando punta, per esempio con un campo `Location gowuwu.Ref` riempito con `gowuwu.RefTo(todos.TodoCommands.Get, TodoID{ID: todo.ID})`, e `web` scriverebbe il path di quel comando. Cosa cambierebbe:
   >
   > - se chi registra sposta `Get`, `Location` cambia da solo;
   > - un output dipenderebbe da un altro comando. Se `Get` non ha una rotta HTTP, bisogna decidere se l'app non parte o se l'header non viene mandato;
   > - gli altri canali dovrebbero decidere cosa farne: sulla CLI potrebbe diventare `todoapp todo get 7`, su MCP il nome del tool con i suoi argomenti.
   >
   > Prima di sceglierlo va provato su un caso vero.

10. **Nomi:** `Core`, `Bind`, `Command`, `Wrap` e `Link` si possono ancora cambiare. Vale anche per quelli della sintassi alternativa.

    > **@akiidjk:**
    >
    > - `Core` resta, come tipo da incorporare (sezione 5). `App` è solo il nome della struct dell'utente, e `gowuwu.App` l'app già pronta.
    > - `Setup` al posto di `Extend`.
    > - `Branch` resta. Anche `Group` andrebbe bene.
    > - `Expose` al posto di `Link`, perché è più chiaro.
    > - `Prepare` al posto di `Hook` (sezione 6).
    > - `Needs` per le dipendenze di un'estensione (sezione 6).
    > - `Wrap`, `Bind` e `Command` restano.
    >
    > Attenzione: il metodo `Command` e il tipo `gowuwu.Command`, quello che riceve `Each` in `IDEADX.md`, è meglio che abbiano nomi diversi.
