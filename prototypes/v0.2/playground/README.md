# Playground

Una todo app vera, scritta con il prototipo v0.2 di gowuwu. Usa ogni concetto di `IDEADX.md` che il prototipo supporta. Lo stato sta in `playground.json`, così il server e la CLI vedono gli stessi dati.

```console
$ go run .            # server su :8080 ($PORT), più cron e la coda
$ go run . --help     # la CLI
$ go run . mcp        # MCP su stdio
$ go test ./...       # i test, anche con -race
```

**Apri http://localhost:8080.** `index.html` è incorporata nel binario e servita su `/`.

- Gli scenari HTTP e MCP partono davvero contro il server, e c'è un campo per inviare richieste tue. Per CLI, coda e cron la pagina mostra il comando da lanciare e l'output registrato.
- **Clicca una stazione della linea** (Regole, Input, … Output) per vedere il codice che gira lì per quel comando, con file e righe. Il server serve i suoi sorgenti su `/source/`, quindi il codice mostrato è sempre quello del repo. La scheda "Collegamento" mostra dove il comando viene collegato in `main.go`.
- `/docs` è Swagger UI sul documento OpenAPI generato, e `/openapi.json` è il documento stesso. Swagger UI arriva da unpkg, quindi serve internet.

Variabili: `PORT`, `PLAYGROUND_DB` (default `playground.json`), `PLAYGROUND_INBOX` (default `inbox/`) e `PLAYGROUND_SWEEP` (default `@every 1m`).

Gli utenti sono fissi. **Il token è il nome**, così i comandi restano corti:

| Utente | Password | Team |
| --- | --- | --- |
| `ada` | `ada-pass` | `core` |
| `bob` | `bob-pass` | `ops`, `core` |
| `eve` | `eve-pass` | nessuno |

## HTTP

Con `curl -d` il body arriva come form: usa `--json`.

```console
$ curl -i localhost:8080/todos -H 'Authorization: ada' --json '{"title":"  Milk ","team":"Core"}'
HTTP/1.1 201 Created
Location: /todos/1
{"id":1,"title":"Milk","by":"ada","team":"core","archived":false}

$ curl localhost:8080/todos --json '{"title":"x"}'                                    # 401 sign_in_first
$ curl localhost:8080/todos -H 'Authorization: ada' --json '{}'                       # 400, con i campi sbagliati
$ curl localhost:8080/todos -H 'Authorization: ada' --json '{"title":"inbox"}'        # 400 title_reserved
$ curl localhost:8080/todos -H 'Authorization: ada' --json '{"title":"$gold"}'        # 402 no_credit
$ curl localhost:8080/todos -H 'Authorization: ada' --json '{"title":"x","token":"bob"}'  # 400: il token nel body non vale
$ curl -i 'localhost:8080/todos?q=milk&page=1' -H 'X-Trace: 1'                         # header Link se c'è un'altra pagina
$ curl -i -X PUT localhost:8080/todos/7 -H 'Authorization: bob' --json '{"title":"Bread"}'   # 201, poi 200
$ curl -X POST localhost:8080/todos/1/archive -H 'Authorization: ada'                 # 200, poi 409 already_archived
$ curl localhost:8080/teams/core/todos -H 'Authorization: bob'                        # 200
$ curl localhost:8080/teams/ops/todos -H 'Authorization: ada'                         # 403 not_a_member
$ curl localhost:8080/todos/export                                                    # text/csv
$ curl -i -X DELETE localhost:8080/todos/7 -H 'Authorization: bob'                    # 204
$ curl -i -X POST localhost:8080/logout                                               # 204 con Set-Cookie
$ curl localhost:8080/session --json '{"name":"ada","password":"ada-pass"}'           # {"token":"ada"}
$ curl localhost:8080/health
$ curl localhost:8080/openapi.json
```

Ogni utente può avere al massimo 20 todo non archiviate. Alla ventunesima arriva un 429 con `Retry-After: 60` e `"max":20`.

## CLI

```console
$ go run . todo create --help                         # solo questo comando, senza Init
$ go run . todo create "  Tea " --team core --authorization ada
$ go run . todo list --q t --page 2
$ go run . todo get 1
$ go run . todo delete 1 --authorization ada          # chiede conferma
$ go run . todo delete 1 --yes --authorization ada
$ go run . team todos core --authorization eve        # error: not a member
$ go run . session logout                             # non stampa il cookie
$ go run . todo sweep                                 # lo stesso comando che gira con cron
```

## MCP

Sono tool `session_me`, `todo_list`, `todo_get`, `todo_create` e `todo_archive`. **Ogni tool chiede `reason`**: lo aggiunge l'estensione `ops.Reasons`.

```console
$ curl localhost:8080/mcp --json '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"todo_get","arguments":{"id":1,"reason":"the user asked"}}}'
$ curl localhost:8080/mcp -H 'Authorization: ada' --json '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"todo_create","arguments":{"title":"from mcp","reason":"asked"}}}'
$ echo '{"jsonrpc":"2.0","id":1,"method":"tools/list"}' | go run . mcp
```

## Cron e coda

- Cron esegue `todo.sweep` ogni minuto, e il comando cancella le todo archiviate.
- Ogni file `*.json` nella cartella `inbox/` è un messaggio della coda. Il server lo legge, lo passa a `Call` e lo rinomina in `.done`. Il token sta fuori da `data`, come un header della coda:

```console
$ echo '{"token":"ada","data":{"title":"from queue"}}' > inbox/1.json
$ echo '{"data":{"title":"x","token":"ada"}}' > inbox/2.json   # sign in first
```

## Dove trovare ogni concetto

| Concetto (`CONCEPTS.md`) | File |
| --- | --- |
| `App`, `Ctx`, canali ed estensioni nell'`App` | `app/app.go` |
| Interfacce `...Commands`, `New`, dipendenze nei campi | `todos/todos.go`, `teams/teams.go` |
| Un file per comando | `todos/*.go` |
| `Add`, `Command`, `Branch`, `.Path`, `.Doc`, estensione per dividere l'app | `main.go` |
| `Call`, `WithUser`, `errors.Is`, `errors.AsType`, `CheckAll` | `main_test.go` |
| Tag `http:"query"`, `http:"header"` e `cli:"flag"` sull'input | `todos/todos.go` (`Search`) |
| `InTransform` e `validate` | `todos/create.go` |
| `result:"*"`, status, `Location`, `Link`, CSV, cookie, 204 | `todos/create.go`, `put.go`, `todos.go`, `export.go`, `auth/auth.go`, `delete.go` |
| Metodo per canale e conferma | `todos/delete.go` |
| Errori: shortcut, `Fail` con status 402, errore con dati e header, `%w` | `todos/create.go`, `archive.go`, `todos.go` |
| Regola con `Wrap` e `Next`, `c.Channel()`, `c.CommandName()` | `ops/ops.go` |
| Regola con input, stesso campo nella regola e nel comando, `Forbidden` | `teams/teams.go` |
| Campi protetti e `securityScheme` | `auth/auth.go` (`Credentials`) |
| `Each`, `cmd.Exposed`, `cmd.Wrap` | `ops/ops.go` (`Reasons`) |
| `Ext[S]`, `Setup`, `NewValue`, `Config`, `Fail`, comandi aggiunti da un'estensione | `auth/auth.go` |
| `Needs` | `health/health.go` |
| `Init`, `Start`, `Ready`, `--help` senza `Init` | `main.go`, `inbox.go`, `ops/ops.go` |
| `Handle`, `Mount`, MCP via HTTP e via stdio, `mcp.ReadOnly`, cron | `main.go`, `health/health.go` |
| Coda con `Start` + `Call` + `WithInput` | `inbox.go` |

## Cosa si scopre usandolo

- **Una regola di `Each` su tutta l'app gira prima di `.SignedIn()`.** `ops.Reasons` legge il body di `todo.create`, quindi senza token un JSON con un campo sconosciuto dà 400, non 401. Il design lo dice nella sezione 6, e `TestHTTP` lo mostra.
- **Cron non ha un token**, quindi un comando con `.SignedIn()` fallisce sempre su cron. Per questo `todo.sweep` è solo su CLI e cron, senza HTTP.
- `ops.Reasons` vale per comando, non per chiamata, come dice il design. Così anche `todo create` sulla CLI mostra `--reason`, anche se lì non serve.

## Cosa manca

Manca perché manca nel prototipo (`IDEADX.md`, sezione 10.6): stream, WebSocket, `Validate`, `Release`, i metodi sull'output, `HTTP()` e `MCP()` sull'input, e gli exit code in base allo status.
