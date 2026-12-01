# gowuwu

Un branch per versione. Ogni branch ha il design e il prototipo di quella versione nella radice, senza cartelle `prototypes/`.

| Branch | Cosa contiene |
| --- | --- |
| `main` | Sempre uguale all'ultima versione (oggi `v0.3.1`) |
| `v0.3.1` | v0.3 più middleware per canale, `auth.OptionalUser` e controllo fail-closed (questo README) |
| `v0.3` | Design in `IDEADX-0.3.md`, prototipo in `gowuwu/` e `example/` |
| `v0.2` | Design in `IDEADX.md` e `CONCEPTS.md`, prototipo in `gowuwu/`, `example/`, `playground/`, `checks/` |
| `v0.1` | Versione deprecata e prime esplorazioni: `prototypes/v0.1-deprecated/`, `prototypes/errtypes/`, `examples/` |

Una versione nuova parte dall'ultima (`v0.3.1` viene da `v0.3`) e `main` avanza solo con fast-forward, quindi `git diff v0.3..v0.3.1` mostra solo le modifiche di quella versione.

---

# gowuwu v0.3.1 (prototipo)

Parte da `v0.3` con due miglioramenti concreti su **middleware per canale** e **sicurezza del login**, più il riepilogo delle proposte ancora aperte sul design di `IDEADX-0.3.md`.

```console
$ cd example
$ go test -race ./...
```

---

## Differenze e fix rispetto a `v0.3`

### 1. Middleware per canale (`WithHTTP`, `WithCLI`, `WithMCP`)

**Problema in `v0.3` (e anche in `v0.2`):**
Un middleware valeva su tutti i canali. Se un comando era esposto sia su HTTP sia su MCP e aveva un middleware `needsReason` (pensato solo per MCP), `reason` finiva comunque in OpenAPI, nella CLI e veniva validato anche su HTTP e `Call`.

**Fix in `v0.3.1`:**
- **API sulla catena:** `WithHTTP`, `WithCLI` e `WithMCP` su `Core[S]` ed `Ext[S]` (`gowuwu/app.go`), con lo stesso stile di `With`, `WithAuth` e `WithRole`:

  ```go
  api := a.HTTP("/v1").
      WithLog().
      WithHTTP(trackHTTP).
      WithCLI(trackCLI).
      WithMCP(needsReason).
      Branch()

  api.HTTP("POST /todos").CLI("todo create").MCP("todo_create").Command(todo.Create)
  api.HTTP("GET /health").Public().Command(health)
  ```

- **Piano per canale (`View`):** `Info` non ha più un'unica lista piatta di `Fields`/`Outside`/`Errors`, ma una `View` per canale (`cmd.For("http")`, `cmd.For("cli")`, `cmd.For("mcp")`) più la vista base `""` per `Call` (`gowuwu/command.go`). I canali (`web`, `cli`, `mcp`) leggono solo la propria vista:
  - su **HTTP / OpenAPI**: `reason` e gli errori solo-MCP non esistono;
  - su **CLI / `--help`**: `--reason` non esiste;
  - su **MCP / `tools/list`**: `reason` appare come parametro richiesto;
  - su **`Call`**: i middleware di canale vengono saltati.
- **Runtime e resolver isolati:** in `cmd.run` i middleware con canale diverso da quello della chiamata vengono saltati (non decodificano, non validano e non eseguono resolver usati solo da loro). In `errors.go`, `public()` verifica gli errori dichiarati nella vista del canale corrente.
- **Controlli in `Build()`:**
  - `WithMCP` senza `mcp.New(...)` in `New` → blocca l'avvio;
  - `WithCLI` su un singolo comando non esposto su CLI → blocca l'avvio;
  - `WithCLI` su un ramo senza nessun comando CLI (nemmeno nei sottorami) → blocca l'avvio.
- **Test:** `TestChannelMiddleware` in `example/main_test.go` e casi `mw_*` in `example/build_test.go`.

---

### 2. Auth più sicura: `auth.OptionalUser` e controllo *fail-closed* con `OnBuild` + `.Public()`

**Problema in `v0.3`:**
1. La differenza tra login obbligatorio (`auth.User`) e facoltativo (`*auth.User`) era un singolo `*`, facile da sbagliare in review.
2. Un comando che non chiedeva `User` e dimenticava `.WithAuth()` diventava pubblico in silenzio (serviva ricordarsi un test).

**Fix in `v0.3.1`:**
- **Core (`gowuwu/app.go`, `gowuwu/command.go`):**
  - `Set(key, value)` sulla catena per attaccare metadati ereditati dai rami, leggibili via `Info.Value(key)`.
  - `OnBuild(func(*Info) error)` per registrare controlli read-only su ogni comando al termine di `Build()` (con file e riga automatici in caso di errore).
  - `Info.UsesExt(name, type)` (e `View.UsesExt`) per sapere se un comando usa un determinato resolver su tutti i canali.
- **Estensione `auth` (`example/auth/auth.go`):**
  - Rimosso il resolver su `*auth.User` e introdotto il tipo esplicito **`auth.OptionalUser`** (con campi privati, `User() (User, bool)`, `SignedIn()` e `auth.Some(u)` per i test). Usare `*auth.User` con `ext:"auth"` o passare `OptionalUser` nel JSON ora blocca `Build()`.
  - Aggiunto **`.Public()`** (usabile su un comando o su un ramo) e il controllo `checkAuth` registrato via `OnBuild`:
    - ogni comando **deve** richiedere `auth.User` (nell'input o tramite `.WithAuth()`/`.WithRole()`), accettare `auth.OptionalUser`, oppure essere marcato `.Public()` — altrimenti `Build()` fallisce;
    - marcare `.Public()` un comando che richiede comunque login (`auth.User` o `.WithAuth()`) fallisce `Build()`.
- **Esempio e test:** aggiornati `example/todos/todos.go` (`Search.User` → `auth.OptionalUser`), `example/main.go` (`todo.Get` marcato `.Public()`), `example/build_test.go` (`pointer ext`, `optional in JSON`, `missing auth`, `public with auth`, `public with user`).

---

## File modificati rispetto a `v0.3`

| Area | File |
| --- | --- |
| Core | `gowuwu/app.go`, `gowuwu/command.go`, `gowuwu/errors.go` |
| Canali | `gowuwu/web/web.go`, `gowuwu/cli/cli.go`, `gowuwu/mcp/mcp.go` |
| Estensione & esempio | `example/auth/auth.go`, `example/app/app.go`, `example/todos/todos.go`, `example/main.go` |
| Test | `example/build_test.go`, `example/main_test.go` |

---

## Proposte ancora aperte (non ancora implementate)

### A. Comandi dimenticati (garanzie su comandi non registrati)
In `v0.3` (e in `v0.2` senza il test `CheckAll`), un comando definito ma non passato a `.Command(...)` sparisce in silenzio. Le due soluzioni proposte, anche combinabili:
1. **Check automatico in `Build()` sui `Service` (`a.Cover(todo)`):** ispeziona i metodi esportati del servizio che restituiscono `gowuwu.Result[...]` (ignorando metodi normali come `Close()`) e fallisce `Build()` se qualcuno non è stato registrato con `.Command(...)` (né escluso con `Ignore`). Limite: non copre funzioni libere di package e usa `runtime.FuncForPC` (`-fm`).
2. **Analyzer statico (`gowuwu vet` con `go/analysis`):** cerca in tutto il modulo qualsiasi funzione o metodo con ritorno `gowuwu.Result[...]` mai passato a `.Command(...)`. Copre anche funzioni libere e factory, con zero overhead a runtime e zero dipendenza da `-fm`.

### B. Canali in `gowuwu.New(...)` o dentro `App` (punto 1.1)
Oggi `.MCP(...)` e `.WithMCP(...)` compilano anche senza `mcp.New(...)` (errore a `Build()`). Spostare i canali nella struct `App` come estensioni darebbe errore in compilazione e unificherebbe `New`, ma introduce vincoli di naming (`web.Routes[App]`, `cli.CommandLine[App]`, `mcp.Tools[App]`), meno flessibilità nei test e più boilerplate generico.
I pro e contro completi sono tracciati in [`OPEN_QUESTIONS.md`](OPEN_QUESTIONS.md).

### C. Input sommati e trappola di `InTransform` (punto 5)
1. Preferire i **resolver** ai middleware con campi duplicati per i controlli legati all'input (es. un resolver `ext:"team"` che legge `teamId`, verifica i permessi di `User` e consegna direttamente `teams.Team` al comando — eliminando sia la duplicazione sia il rischio di `InTransform`).
2. Quando un campo `json` resta comunque condiviso tra middleware e comando, fare in modo che `Build()` blocchi l'avvio se l'input implementa `InTransform`, invece di affidarsi solo alla documentazione.
