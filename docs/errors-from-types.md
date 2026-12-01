# Errori in OpenAPI dai tipi

## Il problema

Gli errori di un comando devono comparire corretti in OpenAPI scrivendoli una volta sola, senza generatori e senza un `.Errors(...)` per op.

Oggi in `IDEADX-improved.md` gli errori di input, di `Provide` e delle estensioni si documentano da soli. Quelli che il comando restituisce, come `ErrNotFound`, si ripetono a mano su ogni rotta con `.Errors(...)`, e prima o poi la lista resta indietro.

La reflection da sola non basta: vede i tipi e le firme, non il corpo delle funzioni. Le due soluzioni qui sotto funzionano perché spostano gli errori dove la reflection guarda: sui tipi.

## L'idea comune: gli errori seguono i dati

Un errore si dichiara sul tipo a cui appartiene, e ogni comando che nomina quel tipo nella firma lo eredita. Il 404 appartiene all'ID, il "reserved" al titolo di una nuova todo.

Al build, per ogni comando, il framework:

1. legge la firma del comando: il tipo di input e i campi del `Ctx`, ma non l'output;
2. percorre quei tipi, i loro campi embedded e i tipi dei campi, ricorsivamente;
3. per ogni tipo raccoglie gli errori dichiarati;
4. toglie i doppioni e scrive il risultato in OpenAPI.

È lo stesso meccanismo che il design usa già per `app.Provide(f, ErrX)`, che documenta l'errore solo nei comandi che usano il valore. Qui lo si estende all'input.

L'output resta fuori di proposito. Un comando che restituisce una `Todo` con dentro un `TodoID` non può dare "todo non trovata" solo per questo: se si camminasse anche l'output, `List` mostrerebbe il 404 di `TodoID`.

Le due soluzioni cambiano solo il passo 3: dove sta la dichiarazione. In A è un metodo sul tipo, in B è una registrazione fuori dal tipo.

## Soluzione A: metodo `Errors()` sul tipo

Il tipo dichiara i suoi errori con un metodo, come fa con `String()` o `MarshalJSON()`.

```go
var (
	ErrNotFound = gowuwu.NewError(404, "todo not found")
	ErrReserved = gowuwu.NewError(400, "this title is reserved")
	ErrTooMany  = gowuwu.NewError(429, "too many todos")
)

type TooMany struct{ Max int }

func (TooMany) Error() string { return ErrTooMany.Error() }
func (TooMany) Unwrap() error { return ErrTooMany }

type TodoID struct{ ID int }

func (TodoID) Errors() []error { return []error{ErrNotFound} }

type NewTodo struct {
	Title string `validate:"required,max=100"`
}

func (NewTodo) Errors() []error { return []error{ErrReserved, TooMany{}} }

type EditTodo struct {
	TodoID
	Title string `validate:"required,max=100"`
	Done  bool
}
```

I comandi restituiscono gli errori come normali `error`:

```go
func (t *Todos) Get(c *gowuwu.Ctx[TodoID]) (Todo, error) {
	return t.db.Get(c, c.In.ID)
}

func (t *Todos) Create(c *gowuwu.Ctx[NewTodo]) (Todo, error) {
	if t.db.Count(c) >= 500 {
		return Todo{}, TooMany{Max: 500}
	}
	return t.db.Insert(c, c.In.Title)
}

func (t *Todos) Update(c *gowuwu.Ctx[EditTodo]) (Todo, error) {
	return t.db.Update(c, c.In.ID, c.In.Title, c.In.Done)
}
```

Nel main non c'è nessun `.Errors(...)`:

```go
g := app.Group("/todos")
g.Post("", todos.Create).Status(201)
g.Get("/{id}", todos.Get)
g.Put("/{id}", todos.Update)
```

- `EditTodo` non dichiara il 404: lo eredita da `TodoID`, che contiene per embedding.
- `TooMany` è un errore-struct: il suo campo `Max` diventa lo schema del corpo del 429. Lo status e il tipo di errore li prende da `ErrTooMany`, restituito da `Unwrap`. Così `errors.Is(err, ErrTooMany)` funziona, e lo status si scrive in un modo solo per tutti gli errori.

## Soluzione B: registrazione `gowuwu.Errors[T](...)`

I tipi restano struct nude, e gli errori si legano al tipo con una riga fuori da esso, una volta sola.

```go
type TodoID struct{ ID int }

type NewTodo struct {
	Title string `validate:"required,max=100"`
}

type EditTodo struct {
	TodoID
	Title string `validate:"required,max=100"`
	Done  bool
}

var (
	_ = gowuwu.Errors[TodoID](ErrNotFound)
	_ = gowuwu.Errors[NewTodo](ErrReserved, TooMany{})
)
```

Errori, comandi e main sono identici ad A.

B in più può legare errori a tipi che non sono tuoi, cosa che con A è impossibile perché in Go non si aggiungono metodi ai tipi di altri package:

```go
var _ = gowuwu.Errors[uuid.UUID](ErrBadUUID)
```

Con questa riga, ogni comando che ha un `uuid.UUID` nell'input mostra `ErrBadUUID` in OpenAPI.

## Cosa esce in OpenAPI

Le due soluzioni producono lo stesso documento: dichiarano gli stessi errori sugli stessi tipi.

| Comando | Input | Errori in OpenAPI | Da dove arrivano |
| --- | --- | --- | --- |
| `todos.get` | `TodoID` | 404 | `TodoID` |
| `todos.create` | `NewTodo` | 400 reserved, 429 con corpo `{ "max": int }` | `NewTodo`, schema letto dai campi di `TooMany` |
| `todos.update` | `EditTodo` | 404, 400 validazione | `TodoID` embedded in `EditTodo`, più i tag |
| tutti | | 400 input non valido, 500 | il framework |

Se domani si aggiunge `todos.archive` con input `TodoID`, il 404 compare da solo.

## Perché si può implementare

Servono solo tre cose che la reflection di Go vede davvero: la firma del comando, la struttura dei tipi e i metodi che un tipo implementa. Un prototipo con la sola stdlib gira e stampa l'output qui sotto.

Un prototipo completo, con tutte e due le soluzioni, un server HTTP vero, lo spec OpenAPI e i test, sta in `prototypes/errtypes/` (branch `v0.1`) (`go test ./...`, `go run ./cmd/spec`).

1. **Dal comando al tipo di input.** `reflect.TypeOf(todos.Get)` dà `func(*Ctx[TodoID]) (Todo, error)`. I generici a runtime sono già istanziati, quindi `Ctx[TodoID]` è un tipo concreto con un campo `In` di tipo `TodoID`: basta `FieldByName("In")`. Il framework cammina il `Ctx` intero, così trova anche i valori dati dalle estensioni.
2. **Il tipo dice se ha errori.** In A: `reflect.PointerTo(t).Implements(errorer)`. Si controlla `*T` perché il suo insieme di metodi comprende anche quelli con receiver puntatore. In B: una ricerca nella mappa `map[reflect.Type][]error`.
3. **Il metodo si chiama su un valore zero.** `reflect.New(t).Interface().(Errorer).Errors()`. Funziona perché `Errors()` restituisce una lista fissa e non legge i campi.
4. **Si visitano tutti i campi.** `NumField()` e `Field(i).Type`, ricorsivamente, con una mappa `seen` contro cicli e doppioni. Così `EditTodo` prende il 404 di `TodoID` anche se definisce un suo `Errors()` che nasconde quello promosso.
5. **Gli errori-struct danno lo schema.** I campi esportati di `TooMany` diventano il corpo del 429. Lo status viene dall'errore restituito da `Unwrap()`, letto con `errors.As`. Funziona già sul valore zero `TooMany{}`.
6. **Gira una volta, al build.** A runtime non costa niente.

Sul linker: il framework deve usare una type assertion a un'interfaccia nota (`.(Errorer)`), mai `MethodByName`. Con `MethodByName` il linker deve tenere tutti i metodi esportati del programma e il binario cresce. Con l'assertion tiene solo i metodi `Errors() []error`.

Output del prototipo:

```text
todos.get
   404 "todo not found"
todos.create
   400 "this title is reserved"
   429 "too many todos" { Max:int }
todos.update
   400 "this title is reserved"
   404 "todo not found"
```

Nel prototipo `EditTodo` ha apposta un suo `Errors()` e `NewTodo` ha il receiver puntatore: escono corretti tutti e due.

Il cuore del percorso:

```go
func collect(t reflect.Type, seen map[reflect.Type]bool, out *[]error) {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice {
		t = t.Elem()
	}
	if seen[t] {
		return
	}
	seen[t] = true
	if reflect.PointerTo(t).Implements(errorerType) {
		*out = append(*out, reflect.New(t).Interface().(Errorer).Errors()...)
	}
	if t.Kind() == reflect.Struct {
		for i := range t.NumField() {
			collect(t.Field(i).Type, seen, out)
		}
	}
}
```

## Pro e contro

A vince su leggibilità e assenza di stato globale. B vince sui tipi che non sono tuoi.

| | A: metodo `Errors()` | B: `gowuwu.Errors[T](...)` |
| --- | --- | --- |
| Dove si scrive | attaccato al tipo, visibile aprendo il tipo e in godoc | dove vuoi: vicino al tipo o tutto in un file |
| Tipi non tuoi (`uuid.UUID`, `time.Time`, `int`) | impossibile: in Go non si aggiungono metodi ai tipi di altri package | sì |
| Input come struct nude | no, l'input ha un metodo in più | sì |
| Stato globale | nessuno: il tipo si porta dietro i suoi errori | una mappa globale, condivisa da più app nello stesso processo e dai test |
| Tra package | automatico: usi un tipo, arrivano i suoi errori | automatico, perché se usi il tipo il suo package è importato |
| Sintassi | Go normale, come `json.Marshaler` o `fmt.Stringer` | `var _ = ...` o un `init()`, un idioma un po' strano |
| Se te lo dimentichi | l'errore manca in OpenAPI, ma il metodo sta accanto al tipo e si nota | uguale, ma la riga può stare lontana dal tipo e si nota meno |
| Implementazione | `Implements` più type assertion | lookup in una mappa |

Limiti comuni a tutte e due:

- **Errori in più:** un'op che prende `TodoID` mostra il 404 anche se non lo restituisce mai. Per un client è innocuo.
- **Errori delle dipendenze:** quelli che non appartengono a nessun tipo della firma, come un timeout del DB, restano un 500 generico.

## Proposta

A come strada normale, B solo per i tipi che non sono nostri. Nel framework sono lo stesso percorso con due fonti, il metodo e la mappa, quindi tenerle entrambe costa poche righe.

Da decidere:

- [ ] `.Errors(...)` sulle rotte resta per i casi rari o sparisce del tutto?
- [x] Lo status degli errori-struct viene da `Unwrap()` verso un errore del framework, lo stesso modo usato per tutti gli altri. Niente `Status() int` sui tipi dell'app.
- [ ] Se lo stesso tipo dichiara errori sia con il metodo sia con la registrazione: si sommano o l'app non parte?
- [ ] La registrazione B è globale o legata all'app (`gowuwu.Errors[T](app, ...)`), così i test non condividono stato?
