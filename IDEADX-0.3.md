# gowuwu 0.3

**gowuwu esegue comandi che possono arrivare da canali diversi**, come HTTP, CLI e MCP.

Un comando è una normale funzione Go con un input. **L'input contiene quello che serve a quella chiamata:** i dati di chi chiama e i valori delle estensioni, come l'utente. La logica sta nel comando.

gowuwu prepara l'input, esegue middleware e comando, e restituisce il risultato o l'errore. Funziona allo stesso modo su tutti i canali e quando un comando viene chiamato dal codice. **Cosa debba gestire oltre a questo è la prima domanda aperta.**

- **Questa è una bozza, da discutere insieme.** Il prototipo è in [`prototypes/v0.3/`](prototypes/v0.3/), e la sezione 9 dice cosa è stato provato.
- **Le domande aperte sono tutte nella sezione 10.**
- gowuwu è solo il core. `auth`, `money` e `ops` sono estensioni di esempio. Il framework non decide come si organizza il codice.

I termini principali sono quattro:

| Termine | Cos'è |
| --- | --- |
| **app** | contiene tutto. Un ramo è una parte dell'app |
| **comando** | una funzione con un input, un output e i suoi errori |
| **middleware** | codice che gira intorno ai comandi |
| **estensione** | aggiunge qualcosa all'app o al framework |

## 1. Un esempio completo

L'`App` dice quali estensioni si usano. **I comandi non la conoscono:**

```go
type App struct {
	gowuwu.Core[App]
	auth.Auth[App] // aggiunge .WithAuth() ed ext:"auth"
}
```

Un comando con il suo input e il suo errore:

```go
type NewTodo struct {
	Title string    `json:"title" validate:"required,max=100"`
	User  auth.User `ext:"auth"` // arriva dall'estensione, mai dal client
}

type TitleTaken struct{ gowuwu.Conflict[TitleTaken] }

func (s *Service) Create(ctx context.Context, in NewTodo) (Todo, gowuwu.Err[TitleTaken]) {
	return s.db.Insert(ctx, in.Title, in.User.Name)
}
```

`main` collega tutto:

```go
app := gowuwu.New(
	App{Auth: auth.New[App](auth.Config{FindUser: db.FindUser})},
	web.New(web.Config{Addr: ":8080"}),
	cli.New(cli.Config{}),
	mcp.New(mcp.Config{}),
)
todo := &todos.Service{DB: db}

// chiede User, quindi serve il login
app.HTTP("POST /todos").CLI("todo create").MCP("todo_create").Command(todo.Create)

// non chiede User, ma serve il login
app.WithAuth().HTTP("DELETE /todos").Command(todo.DeleteAll)

app.Run()
```

```console
$ curl localhost:8080/todos -H 'Authorization: ada' --json '{"title":"Milk"}'
{"id":1,"title":"Milk","by":"ada"}

$ todoapp todo create Milk --authorization ada
{
	"id": 1,
	"title": "Milk",
	"by": "ada"
}
```

## 2. I comandi

```go
func(ctx context.Context, in Input) (Output, gowuwu.Err[...])
```

**Va bene qualsiasi funzione con questa firma:**

```go
app.HTTP("POST /todos").Command(todo.Create)          // metodo
app.HTTP("POST /payments").Command(todos.Pay)         // funzione
app.HTTP("POST /rename").Command(todos.Rename(db))    // funzione che restituisce il comando
app.HTTP("POST /echo").Command(todos.Echo[NewTodo])   // funzione generica
```

- Senza input si usa `gowuwu.NoInput`, senza output `gowuwu.NoOutput`, senza errori `gowuwu.NoErrors`.
- **Le dipendenze uguali per tutte le chiamate stanno in una struct**, come `Service{DB: db}`. Quello che cambia a ogni chiamata arriva dall'input.

**Un test non ha bisogno dell'app:**

```go
todo, err := service.Create(ctx, todos.NewTodo{Title: "Milk", User: auth.User{Name: "ada"}})
```

### Chiamare un comando dal codice

`Command` restituisce il comando con i suoi tipi:

```go
create := app.HTTP("POST /todos").Command(todo.Create)

todo, err := create.Call(ctx, todos.NewTodo{Title: "Milk"})
```

`Call` esegue middleware, resolver e validazione, e restituisce l'errore originale. Con un input sbagliato non compila. Prima serve `Build`: lo chiamano `Run`, `Exec` e `web.Handler`.

**`create.Call` è una normale funzione**, quindi una coda non deve conoscere gowuwu:

```go
type Queue struct {
	Create func(context.Context, todos.NewTodo) (todos.Todo, error)
}

queue := Queue{Create: create.Call}
```

Se il messaggio contiene un `User`, `Call` lo sostituisce con quello del resolver. **Il login si passa nel contesto, e solo dopo averlo verificato:**

```go
queue.Create(auth.WithUser(ctx, user), in)
```

`gowuwu.WithInput(ctx, ...)` passa invece l'input a un middleware o a un resolver. Se un campo `json` è anche nell'input del comando, vale quello del comando.

## 3. La catena

**Prima si descrive, poi si chiude:** `Command` crea un comando, `Branch` un ramo.

```go
create := app.
	HTTP("POST /todos").
	CLI("todo create").
	MCP("todo_create").
	Doc(gowuwu.Doc{Summary: "Create a todo"}).
	Command(todo.Create)

admin := app.HTTP("/admin").CLI("admin").MCP("admin").WithRole("admin").Branch()
admin.HTTP("POST /ban").CLI("ban").MCP("ban").Command(user.Ban)
```

| Prima di | `HTTP` | `CLI` e `MCP` |
| --- | --- | --- |
| `Command` | metodo e path: `"POST /ban"` | nome: `"ban"` |
| `Branch` | prefisso: `"/admin"` | prefisso: `"admin"` |

Qui il comando diventa `POST /admin/ban`, `admin ban` e `admin_ban`.

- **Ogni canale ha il suo indirizzo.** Non c'è un altro nome, e rinominare una funzione Go non cambia l'API.
- **Un prefisso da solo non espone niente.** Senza `.MCP(...)`, un comando in `admin` non diventa un tool.
- **Ogni catena è nuova.** Quello che aggiunge non cambia l'app o il ramo da cui parte:

```go
admin.WithLimit(5).HTTP("POST /reset").Command(reset) // il limite vale solo qui
admin.HTTP("GET /users").Command(listUsers)           // qui no
```

- **Un ramo può cambiare solo il path:** `v1 := app.HTTP("/v1").Branch()`.
- **Per usare un middleware su più comandi si crea un ramo:** `api := app.With(log).Branch()`.

**Bloccano l'avvio, con file e riga:**

| Codice | Errore |
| --- | --- |
| `app.WithAuth()` da solo | la catena non è chiusa |
| due `Command` sulla stessa catena | la catena è già chiusa |
| un ramo senza comandi | il ramo è vuoto |
| `HTTP("/x").Command(f)` o `HTTP("PSOT /x").Command(f)` | serve `"POST /x"` |
| `HTTP("POST /x").Branch()` | serve un prefisso come `"/admin"` |
| due volte `HTTP` nella stessa catena | `HTTP` c'è già |
| due comandi con lo stesso indirizzo | è già usato, con la riga dell'altro |
| `.MCP("x")` senza `mcp.New(...)` | manca il canale |

Dopo `Build` l'app non può cambiare: i metodi che la modificano vanno in panic e indicano la riga. `.WithAuth()` dopo `.Command(...)` non compila.

## 4. L'input

**Ogni campo dice da dove arriva:**

```go
type Search struct {
	Query string     `json:"query" http:"query=q"`
	Trace string     `json:"trace" http:"header=X-Trace" cli:"flag=trace-id"`
	User  *auth.User `ext:"auth"`
}
```

| Tag | Da dove arriva |
| --- | --- |
| `json:"query"` | è un valore normale, con questo nome su ogni canale |
| `json` + il tag di un canale | quel canale lo legge da dove dice il tag, gli altri come un valore normale |
| solo `header`, `cookie` o `flag` | **arriva solo dai canali con il tag**. Negli altri resta vuoto |
| `ext:"auth"` | **arriva solo da un resolver**, mai dal client |
| `json:"-"` | non arriva da nessuna parte. Lo può usare `InTransform` |

**Se un campo esportato non dice da dove arriva, l'app non parte:**

```go
User auth.User `etx:"auth"` // sbagliato: senza questa regola potrebbe arrivare dal JSON
```

- Anche i campi esportati delle struct annidate hanno bisogno di `json`. Fanno eccezione i tipi che leggono da soli il proprio JSON o testo, come `time.Time`.
- Una struct incorporata senza tag aggiunge i suoi campi all'input.
- **Se un resolver fornisce un tipo, quel tipo non può arrivare dal client**, nemmeno da un puntatore, una lista o una mappa. `ext` funziona sui campi dell'input, anche se vengono da una struct incorporata, ma non dentro gli altri campi.
- Un campo che non esiste dà 400.

Su HTTP, i valori normali arrivano:

| Campo | Da dove |
| --- | --- |
| con `http:"path"`, `"query"`, `"body"`, `"header=..."` o `"cookie=..."` | da dove dice il tag |
| con lo stesso nome di un `{parametro}` | path |
| gli altri, con GET e DELETE | query |
| gli altri, con POST, PUT e PATCH | body JSON |

Con `path` e `query` si può cambiare nome, come in `http:"query=q"`. Per `body` vale il nome di `json`.

Sulla CLI i valori normali sono opzioni o argomenti: `todo get --id 1` e `todo get 1` sono uguali. Su MCP sono i parametri del tool.

**Il core controlla i tag dei canali anche se l'app non li usa.** Per esempio, `http:"qurey=q"` e `header:"X"` bloccano l'avvio.

### Preparare e controllare

```go
func (in *NewTodo) InTransform(context.Context) error {
	in.Title = strings.TrimSpace(in.Title)
	return nil
}
```

Poi si controllano i tag `validate`. L'errore elenca i campi sbagliati:

```json
{"title":"Bad Request","status":400,"code":"invalid_input","detail":"the input is not valid",
 "errors":[{"field":"title","message":"is required"}]}
```

Una regola sconosciuta o per un altro tipo blocca l'avvio.

### L'ordine

1. I middleware, dall'esterno all'interno. Ognuno riempie il suo input quando tocca a lui.
2. L'input del comando.
3. Il comando.

**Ogni input si riempie così:**

1. I resolver per i campi `ext`. **Un login mancante dà quindi 401 anche se il JSON è sbagliato.**
2. La lettura degli altri campi.
3. I valori di `ext`, che **sostituiscono sempre** quelli già presenti.
4. `InTransform`. Dopo, i valori di `ext` vengono scritti di nuovo.
5. `validate`.

Se il primo middleware legge un valore normale, un JSON sbagliato può dare 400 prima del login. **Conviene quindi mettere prima il login.**

**Se più input usano lo stesso nome `json`, ricevono lo stesso valore.** Un middleware non può controllare `teamId: 7` mentre il comando legge `teamId: 8`. Se il tipo o i tag dei canali sono diversi, l'app non parte. `InTransform` può però cambiare uno dei due valori: non va usato sui campi che decidono i permessi.

## 5. L'output

**Senza tag, tutto l'output è il risultato.** I tag servono per status e header:

```go
type Created struct {
	Status   int    `http:"status=201"`
	Location string `http:"header=Location"`
	Todo     `result:"*"`
}
```

- **O nessun campo ha un tag `http` o `result`, o ce l'hanno tutti.** Altrimenti l'app non parte, così un token dimenticato non finisce nella risposta. I campi privati e quelli con `json:"-"` non contano.
- Con `http:"status=200,201"` il comando sceglie lo status. Zero vuol dire il primo. Uno status che non è nel tag dà 500.
- Con `http:"header=Set-Cookie"` un campo può essere un `http.Cookie`.
- **CLI e MCP ricevono solo il risultato**, quindi non mostrano status, header o cookie.
- **Se mancano tutti i tag, il framework non può accorgersi di un campo da nascondere.**
- `result:"*"` sta su un solo campo. Il suo tipo non può contenere altri tag `http` o `result`.

I nomi nel JSON vengono dai tag `json`. Il core usa `encoding/json/v2`.

## 6. Gli errori

**Un errore è un tipo, e si scrive nella firma.** Chi registra il comando non deve elencarlo:

```go
type TodoNotFound struct{ gowuwu.NotFound[TodoNotFound] }

func (s *Service) Get(ctx context.Context, in TodoID) (Todo, gowuwu.Err[TodoNotFound])
```

Tra `[]` si scrive il nome dell'errore. Da lì vengono il codice `todo_not_found` e il messaggio `todo not found`. Se il nome è sbagliato, l'app non parte.

- Si può usare da `Err` a `Err8`, oppure `NoErrors`.
- **Comandi, middleware e resolver dichiarano gli errori allo stesso modo.**
- Si può restituire anche un errore avvolto con `%w`. Chi usa `Call` lo trova con `errors.Is` o `errors.AsType`. Il testo aggiunto intorno non arriva al client.
- Un errore non dichiarato dà un 500 generico, e il log dice quale manca. Vale anche per un panic, che i middleware vedono come un errore.
- Due errori diversi dello stesso comando non possono avere lo stesso codice.

### Le categorie

**Nel core non ci sono status HTTP.** Ogni errore ha una categoria, e ogni canale la traduce:

| Categoria | HTTP |
| --- | --- |
| `Invalid` | 400 |
| `Unauthenticated` | 401 |
| `Forbidden` | 403 |
| `NotFound` | 404 |
| `Conflict` | 409 |
| `Limited` | 429 |
| `Unavailable` | 503 |
| `Timeout` | 504 |

Se su HTTP serve un altro status, lo dice il tag:

```go
type NoCredit struct {
	gowuwu.Forbidden[NoCredit] `http:"status=402" message:"no credit left"`
}
```

`code` e `message` cambiano codice e messaggio. La scelta delle categorie è ancora da confermare (sezione 10).

### Errori con dei dati

```go
type TooManyCalls struct {
	gowuwu.Limited[TooManyCalls]
	RetryAfter int `http:"header=Retry-After"`
	Max        int `json:"max"`
}
```

```json
{"title":"Too Many Requests","status":429,"code":"too_many_calls","detail":"too many calls","max":10}
```

- **Ogni campo esportato ha `json` o il tag di un canale.** Con `json` va nella risposta, con `http` diventa un header.
- Su HTTP, `type`, `title`, `status`, `code`, `detail`, `errors` e `instance` sono riservati. Un errore che usa questi nomi nel JSON blocca l'avvio.
- Per un messaggio che contiene dei dati si scrive `Error()`.

In OpenAPI, ogni comando mostra solo i codici che può restituire:

```yaml
code: {type: string, enum: [todo_not_found]}
```

Se uno status ha errori con e senza dati, lo schema è un `oneOf`.

## 7. I middleware

**Un middleware è come un comando, con in più `next`.** Ha un suo input e gli errori nella firma, ma non vede l'output:

```go
func log(ctx context.Context, _ gowuwu.NoInput, next gowuwu.Next) gowuwu.NoErrors {
	err := next(ctx)
	slog.Info("call", "command", gowuwu.Current(ctx).Command.String(), "err", err)
	return err
}

api := app.With(log).Branch()
```

`gowuwu.Current(ctx)` dice anche su quale canale gira la chiamata. Con `Call` il canale è vuoto.

**Il suo input può leggere header o valori normali:**

```go
type reason struct {
	Reason string `json:"reason" validate:"required"`
}

func needsReason(ctx context.Context, in reason, next gowuwu.Next) gowuwu.NoErrors {
	return next(ctx)
}
```

La struct del comando non cambia. **HTTP, CLI, MCP e OpenAPI sommano gli input** di middleware, resolver e comando. Se più input usano lo stesso nome, appare una volta sola. OpenAPI somma anche gli errori.

In un middleware o in un resolver, **un campo con `header`, `cookie` o `flag` non può avere anche `json`**. Così un messaggio o un modello non può impostare un token.

**Per modificare l'output si usa una normale funzione intorno al comando:**

```go
app.HTTP("POST /share").Command(audit.Record("shared", todo.Share))
```

**Anche un controllo che dipende dall'input, come quello del team, può stare nel comando:**

```go
if err := s.teams.Check(ctx, in.User, in.TeamID); err != nil {
	return Todo{}, err
}
```

Se restituisce `NotAMember`, quell'errore va nella firma del comando.

## 8. Le estensioni

**Un'estensione è una struct con dentro `gowuwu.Ext[S]`.** `S` è l'`App` dell'utente:

```go
type Auth[S any] struct {
	gowuwu.Ext[S]
	cfg Config
}

func New[S any](cfg Config) Auth[S] { return Auth[S]{cfg: cfg} }
```

La configurazione si passa una volta sola, quando si crea l'app. I tipi sono controllati quando si compila.

**La regola è semplice:**

| | Dove si scrive |
| --- | --- |
| lo usa l'utente nella catena | in un **metodo** |
| deve saperlo il framework | in **`Setup`** |

### `Setup`

È facoltativo. **Il framework lo chiama una sola volta, dentro `New`:**

```go
func (a *Auth[S]) Setup(app *gowuwu.App) error {
	if a.cfg.FindUser == nil {
		return errors.New("needs auth.Config{FindUser: ...}")
	}
	app.Resolver("auth", a.findUser) // *User
	app.Resolver("auth", needUser)   // User
	app.OnOpenAPI(describe)
	return nil
}
```

Se restituisce un errore, `Build` fallisce. **Non deve aprire connessioni**, perché gira anche per l'aiuto della CLI e per OpenAPI.

### I resolver

**`Resolver` registra la funzione che crea un valore, non il valore.** La funzione è come un comando:

```go
type credentials struct {
	Token string `http:"header=Authorization" cli:"flag=authorization" mcp:"header=Authorization"`
}

// senza login restituisce nil
func (a *Auth[S]) findUser(ctx context.Context, in credentials) (*User, gowuwu.NoErrors)
```

**Un resolver può usarne un altro:**

```go
type maybeSignedIn struct {
	User *User `ext:"auth"`
}

func needUser(_ context.Context, in maybeSignedIn) (User, gowuwu.Err[SignInFirst]) {
	if in.User == nil {
		return User{}, SignInFirst{}
	}
	return *in.User, nil
}
```

- **La chiave è il nome più il tipo.** `auth` può quindi dare sia `User` sia `*User`.
- **In ogni chiamata, un resolver gira al massimo una volta, e solo se serve.** Poi il framework riusa il suo valore, o il suo errore. Due chiamate non lo condividono mai.
- **`auth.User` richiede il login. Con `*auth.User` è facoltativo**, e senza login il valore è `nil`. Se il DB non risponde, entrambi danno 500.
- Se due resolver dipendono l'uno dall'altro, l'app non parte.
- `WithUser` va usato prima di `Call`.

Un oggetto uguale per tutte le chiamate, come un DB, non ha bisogno di un resolver: sta nei campi della struct che lo usa.

### I metodi della catena

**Go rende disponibili sull'`App` i metodi esportati dell'estensione.** Per far continuare la catena, un metodo restituisce il `*S` di `With`, `Doc`, `Chain` o di un canale:

```go
type signedIn struct {
	User User `ext:"auth"`
}

func (a *Auth[S]) WithAuth() *S {
	return a.With(func(ctx context.Context, _ signedIn, next gowuwu.Next) gowuwu.NoErrors {
		return next(ctx)
	})
}

func (a *Auth[S]) WithRole(role string) *S {
	return a.With(func(ctx context.Context, in signedIn, next gowuwu.Next) gowuwu.Err[WrongRole] {
		if in.User.Role != role {
			return WrongRole{}
		}
		return next(ctx)
	})
}
```

**`WithAuth` chiede `User` come un comando.** Così la logica del login sta solo nei resolver, e OpenAPI riceve da solo il 401 e `Authorization`. `WithRole` richiede già il login.

| Il comando | Si scrive |
| --- | --- |
| usa l'utente | ``User auth.User `ext:"auth"` `` nell'input |
| ha bisogno del login, ma non dell'utente | `app.WithAuth()` |

**Attenzione:** se un comando non usa l'utente e manca `.WithAuth()`, è pubblico. Serve un test.

**Se un metodo aggiunge più cose, usa `Chain`:**

```go
func (o *Ops[S]) WithOps(max int) *S {
	return o.Chain(func(chain *gowuwu.App) {
		chain.With(log).With(limit(max))
	})
}
```

Serve perché `o.With(log).With(limit(max))` non compila. Dentro l'estensione `S` può essere qualsiasi tipo, quindi Go non sa che `*S` ha il metodo `With`. Invece `chain` è un `*gowuwu.App`, un tipo conosciuto. `Chain` non può chiudere la catena.

- Un metodo che restituisce altro si può chiamare, ma **interrompe la catena**.
- **Un metodo che non deve usare l'utente va scritto in minuscolo.** Anche i campi esportati sono visibili sull'`App`.
- Se due estensioni hanno un metodo con lo stesso nome, `app.WithSame()` non compila. Si può scrivere `app.Auth.WithSame()`.
- Ogni catena copia l'estensione. I dati condivisi, come una cache o dei contatori, vanno dietro un puntatore e devono supportare più chiamate insieme.

### Insegnare cose nuove al framework

```go
func (*Support[S]) Setup(app *gowuwu.App) error {
	app.Type[Money](gowuwu.Schema{Type: "string", Example: "10.50"})
	app.Rule("positive", func(m Money, _ string) error {
		if m.cents == 0 {
			return errors.New("must be more than 0.00")
		}
		return nil
	})
	return nil
}
```

| Metodo | Cosa fa |
| --- | --- |
| `Type` | descrive un tipo in OpenAPI e MCP. Il tipo sa già leggere e scrivere il suo testo o JSON |
| `Rule` | aggiunge una regola a `validate`, per un tipo preciso |
| `OnOpenAPI` | modifica il documento alla fine, con i tipi di `gowuwu/openapi` |

**Gli hook si chiamano `On...`**: gowuwu chiama quella funzione quando succede qualcosa, come `OnOpenAPI` quando il documento è pronto. `Resolver`, `Type` e `Rule` invece aggiungono qualcosa al framework.

Anche l'utente può usare questi metodi e `Resolver`. `auth` usa `OnOpenAPI` per descrivere il login. **Un'estensione non deve per forza importare un canale**, perché i tag sono solo testo.

### Offrire dei comandi

**Un'estensione offre normali funzioni. Chi la usa sceglie canali, path e middleware:**

```go
api.HTTP("GET /me").CLI("whoami").Command(auth.Me)
```

Può anche aggiungere un comando in `Setup`. In quel caso, però, il comando non passa dai middleware dei rami dell'utente.

### Cosa non può fare

- Creare un canale: **i canali sono fissi**, e li può aggiungere solo gowuwu.
- Proteggere da sola i comandi dell'utente.
- Aggiungere campi alle loro struct di input.
- Modificare l'output con un middleware.

**Se una cosa non estende il framework, non deve essere un'estensione.** Per esempio, un'estensione che serve solo ad avere `app.DB` non estende niente: il DB va nei campi di `Service`.

## 9. Il prototipo

Il prototipo è in [`prototypes/v0.3/`](prototypes/v0.3/):

| Cartella | Contenuto |
| --- | --- |
| `gowuwu/` | core, HTTP, CLI, MCP e tipi di OpenAPI |
| `example/` | un'app con `auth`, `money` e `ops`, e tutti i test |

```console
$ cd prototypes/v0.3/example
$ go test ./...
$ go run .
$ go run . todo create Milk --authorization ada
$ go run . --help
```

**I tipi si leggono con la reflection una volta sola, durante `Build`.** Poi le chiamate usano queste informazioni e lavorano solo sui valori. Anche `web.Handler(app)` e `web.Spec(app)` chiamano `Build`, ma non aprono porte.

Con Go 1.27.4 i test passano normalmente e con `-race`, `-trimpath`, `-ldflags=-s` e senza ottimizzazioni.

**Funzionano nei test:**

- **Utente:** i tentativi di falsificarlo da body, query, header sbagliati, CLI, MCP su HTTP, MCP da stdin, `Call` e un messaggio della coda sono bloccati. 200 utenti insieme non si scambiano.
- **Input:** tipi annidati e ricorsivi, valori condivisi tra middleware e comando, `WithInput`, regole e `InTransform`.
- **Resolver:** una sola esecuzione con più middleware, con `User` e `*User` insieme o se un middleware riprova.
- **Catena:** rami annidati, prefissi, `Chain` prima e dopo l'indirizzo, e gli errori all'avvio con la riga.
- **Errori:** categorie, 402, dati, header, errori non dichiarati, panic, `==` ed `errors.AsType`.
- **Canali:** HTTP, CLI con aiuto, MCP su HTTP e da stdin. OpenAPI ha errori, schemi e login obbligatorio o facoltativo.

Ho provato anche il programma vero, con HTTP, CLI e MCP da stdin. Con SIGTERM, il server e `todoapp mcp` si fermano.

**A parte, ho controllato che questi errori non compilino:** un comando che restituisce solo `error`, un input sbagliato in `Call`, `.WithAuth()` senza `auth`, una configurazione del tipo sbagliato e un canale scritto da altri.

**MCP è solo una base:** mancano `initialize`, le sessioni e il controllo di `Origin`. La validazione conosce `required`, `omitempty`, `min`, `max` e le regole aggiunte con `Rule`. Le altre parti mancanti sono nella sezione 10.

Non sono stati provati i cookie, un output CSV, un client generato da OpenAPI e un middleware che chiama `next` più volte in parallelo. Quest'ultimo caso non è supportato.

## 10. Domande aperte

### 1. Che cos'è un framework? Una crisi esistenziale per akiidjk

**Tutto comincia da una domanda innocente:**

```console
$ todoapp --help
```

Chiediamo all'app solo una cosa: *"Cosa sai fare?"* Ma in un `main` come questo, prima di rispondere si collega al DB e poi al mailer:

```go
db := openDB()         // si collega subito
mailer := openMailer() // anche lui

todo := &todos.Service{DB: db, Mailer: mailer}
app.CLI("todo create").Command(todo.Create) // usa solo il DB
app.CLI("invite").Command(todo.Invite)      // usa il DB e il mailer

app.Run() // solo qui gowuwu scopre che volevamo --help
```

**Bisogna collegarsi al mondo intero solo per dire chi si è?**

Quando gowuwu legge `--help`, è già tardi. Con `todo create` succede lo stesso: il comando usa solo il DB, ma il mailer è già collegato. Alcuni client, come quelli di `database/sql`, di solito si collegano solo quando servono. **Altri si collegano appena nascono**, e il problema resta.

#### Si può essere responsabili di ciò che non si conosce?

gowuwu conosce `User`, perché è nell'input. Non conosce invece `s.DB`. **Per lui `todo.Create` è una porta chiusa:** sa come bussare, non cosa c'è dentro.

| Dipendenza | Esempio | gowuwu la conosce? |
| --- | --- | --- |
| della **chiamata** | l'utente | sì, è nell'input |
| dell'**applicazione** | DB, mailer | no, è già dentro la funzione |

Per aprire solo quello che serve **prima** di eseguire un comando, gowuwu dovrebbe conoscerne le dipendenze. **Ma se impara cosa c'è dietro ogni porta, è ancora quello che esegue i comandi o è diventato il padrone di casa?**

#### Chi ti chiama deve averti anche creato?

Si dice che una libreria la chiami tu, mentre un framework chiama te. **Ma chi ti chiama deve anche sapere come sei nato, cosa possiedi e quando devi morire?**

| | Il direttore d'orchestra | Il padrone del teatro |
| --- | --- | --- |
| **gowuwu gestisce** | comandi e canali | tutta l'applicazione |
| **in pratica** | dice ai musicisti quando suonare | apre il teatro, porta gli strumenti e spegne le luci |
| **DB e mailer** | li gestisce il codice dell'utente | gowuwu decide quando aprirli e chiuderli |
| **pro** | il core resta piccolo, e le risorse restano normale codice Go | apertura e chiusura sono gestite in un solo posto |
| **contro** | chi scrive l'app deve gestire anche casi come `--help` | per aprire in anticipo solo quello che serve, gowuwu deve sapere cosa usa ogni comando. Il core cresce |

**Il dubbio è che gowuwu abbia già un piede nel teatro.** Con `Run` avvia i canali, riceve SIGTERM e aspetta le richieste HTTP in corso. Per ora gestisce solo i suoi canali. Ma chi decide quando finisce lo spettacolo **deve anche avvisare chi spegne le luci?**

#### A che punto siamo

**Per ora preferiamo il direttore d'orchestra:** gowuwu esegue i comandi e gestisce i canali. Si occupa della vita di una chiamata, non di quella di un DB. **Però non è ancora deciso, e il problema di `--help` resta vero.** Scegliere il confine non basta a risolverlo: dice solo **a chi tocca farlo**. Per questo non abbiamo ancora scelto nessuna API per aprire e chiudere le risorse.

akiidjk, prima di cercare una soluzione, vorremmo sapere cosa ne pensi:

1. **Direttore o padrone del teatro?** Dove finisce gowuwu e dove comincia l'applicazione? Perché?
2. **Se `--help` apre un DB, di chi è la responsabilità?** Di gowuwu o di chi ha scritto `main`? E se un comando apre risorse che non usa?
3. **Se gowuwu è il direttore, dove deve fermarsi `Run`?** Può gestire SIGTERM senza occuparsi delle risorse? E una coda che lavora da sola fa parte dell'orchestra o del teatro?
4. **Se è il padrone del teatro, come scopre cosa usa un comando?** Non vorremmo mettere il DB in ogni input, perché `ext` serve per i valori della chiamata. Vale la pena avere un core più grande?

*Forse un framework non si definisce da tutto quello che può fare, ma da quello che sceglie di non fare.* **Resta da capire se qui non fare qualcosa è una scelta o una scusa.**

### 2. Come si staccano gli errori da HTTP?

**La proposta nel prototipo è una categoria nel core.** Il tag serve solo per le eccezioni:

```go
type TodoNotFound struct{ gowuwu.NotFound[TodoNotFound] }

type NoCredit struct {
	gowuwu.Forbidden[NoCredit] `http:"status=402"`
}
```

L'alternativa è **un tag per ogni canale**, senza categorie. Però, se si aggiunge un canale, bisogna aggiornare tutti gli errori, anche quelli delle estensioni esterne:

```go
type TodoNotFound struct {
	gowuwu.Fail[TodoNotFound] `http:"status=404" cli:"exit=4"`
}
```

Vanno scelti anche le categorie e gli exit code della CLI.

### 3. I canali si passano a `New`?

```go
gowuwu.New(App{...}, web.New(web.Config{Addr: ":8080"}), cli.New(cli.Config{}))
```

**È la forma del prototipo.** La configurazione è tipata, e un canale scritto da altri non compila. Però `.HTTP(...)` compila anche senza `web.New(...)`: l'errore arriva all'avvio.

### 4. Vanno bene queste regole per i tag dell'input?

- `path`, `query` e `body` hanno sempre bisogno anche di `json`, che dà il nome sugli altri canali.
- Un campo con solo `header`, `cookie` o `flag` resta vuoto sugli altri canali, **anche in un comando**.
- Anche i campi annidati hanno bisogno di `json`. I tipi di altre librerie senza `json` e senza una loro lettura non si possono quindi usare.

### 5. Come si fermano i canali?

**Va deciso qualunque sia la risposta alla prima domanda**, perché i canali sono di gowuwu. Con SIGTERM, ora HTTP rifiuta le nuove richieste e aspetta quelle in corso fino a 10 secondi. Un secondo segnale chiude subito il programma. Restano da decidere:

- **Cosa fa `Run` se c'è un errore.** Ora chiude il programma, quindi i `defer` di `main` non girano. La proposta è restituire l'errore.
- **Cosa succede dopo i 10 secondi.** `Run` finisce anche se una richiesta è ancora in corso, e quella richiesta potrebbe usare un DB che `main` sta chiudendo.
- **Cosa succede a `ctx`.** Quando arriva il segnale, viene annullato subito sulla CLI e su MCP da stdin, ma non su HTTP.
- **Come si sa** che i canali sono pronti.

### 6. Come si sceglie un middleware per tutti i comandi di un canale?

Per esempio, `reason` deve valere solo per i comandi su MCP. **Per ora si mettono in un ramo:**

```go
tools := app.With(needsReason).Branch()
tools.MCP("todo_create").Command(todo.Create)
```

È semplice, ma non trova da solo tutti i comandi MCP. Se un comando è anche su HTTP, il middleware gira anche lì e deve controllare `gowuwu.Current(ctx).Channel`. Il suo input viene però validato su tutti i canali.

### 7. Come si trovano i comandi dimenticati?

Se non si chiama `Command`, una funzione non è esposta e nessuno avvisa. **Per ora serve un test sui canali.**

### 8. Cosa manca?

Va deciso come scrivere queste parti nella nuova forma, e poi vanno provate:

- cron e gli stream;
- gli handler `net/http`, i WebSocket e i middleware `net/http`;
- come mettere MCP sullo stesso server di HTTP. Per ora `mcp.Handler(app)` si può solo montare a mano;
- i metodi per canale su input e output, come la conferma della CLI;
- `Validate` per i controlli su più campi e tutti i tag di `go-playground/validator`;
- gli header di risposta impostati da un middleware;
- `time.Duration` nel JSON;
- cosa succede se un comando usa `Call` su un altro comando.

Un oggetto globale da usare con `ext`, come `decorate` in Elysia, **si può aggiungere in futuro**. Può usare un resolver che restituisce sempre lo stesso oggetto.

### 9. Il possibile bug di Go con `Err`

**Riguarda Go 1.27.4** e il codice generico che trasforma `Err` in un normale `error`:

```go
func run[O any, L failures](f func() (O, Result[L])) (O, error) {
	return f() // sbagliato: poi ==, errors.AsType e una type assertion possono fallire
}
```

Con `out, err := f()` e poi `return out, err` funziona, quindi il framework fa così. Le normali forme dei comandi non hanno problemi. Il test è in [`prototypes/v0.2/checks/go-error-bug`](prototypes/v0.2/checks/go-error-bug/).

Va ridotto a un esempio minimo, provato con altre versioni di Go e cercato tra le sue issue. Se non c'è, va segnalato. Il test va anche aggiunto alla CI.

### 10. Aggiungiamo gRPC?

Va prima fatto un prototipo, e si aggiunge **solo se resta semplice**. Starebbe in un modulo separato.

**La proposta è usare solo `api.proto`**, che contiene già i numeri dei campi e quelli riservati. Il file va nel repo, e la CI lo confronta con quello su `main`. Se si perde, i numeri possono cambiare. Vanno provati i casi più complessi, come campi annidati, stream ed errori con dati.
