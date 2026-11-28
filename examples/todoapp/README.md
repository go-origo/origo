# todoapp

L'app di todo di `IDEADX.md`, scritta per intero e divisa in file. Serve per vedere tutto il framework in un colpo solo.

Il codice non compila, perché gowuwu non esiste ancora. Le parti in Go puro (`store.go`, `model.go`, `auth.go`, `config.go`) invece girano.

## I file

| File | Cosa contiene | Sezioni di IDEADX |
| --- | --- | --- |
| `main.go` | Solo il cablaggio: builder `app.New("todoapp")`, moduli, plugin, gruppi e op. È l'unico file che sa dove gira un comando | 2, 3, 10, 11, 12 |
| `config.go` | La config dall'ambiente. Il framework non legge config | |
| `model.go` | `User`, `Org`, `Todo` e l'enum `Status` | 1 |
| `errors.go` | Tutti i problem dell'app, compreso uno tipato (`ErrTooMany` con `Quota`) | 6 |
| `perms.go` | Permessi, ruoli e regole sulle righe | 11 |
| `plugins.go` | `session` (Provide), `org` (Provide che dipende da User, più un Guard), `reqid` (valore con nome + logger/header), `slowlog` (Around con `c.Op()` e `c.Channel()`) | 9 |
| `auth.go` | `verify` con una tabella di token fissa | 9 |
| `todos.go` | CRUD: query, path, JSON, form + redirect (`app.SeeOther`), cookie, `*T`, `opt.Nullable`, `Validate`, regole sulle righe | 1, 5, 6, 7, 11 |
| `io.go` | Export NDJSON con `iter.Seq2`, import CSV atomico con `body:"raw"`, `plugin:"reqid.id"` e `app.OK` | 6, 13 |
| `hooks.go` | Webhook GitHub: header, body raw, nessuna sessione, nessun rate limit di API | 5, 9 |
| `jobs.go` | Il cron `remind` | 8 |
| `store.go` | Lo store in memoria (`DB`, `OpenDB`) con controlli quota atomici | |
| `internal/cleanup` | Service di dominio puro che espone il comando `Purge` (non è un modulo) | 1, 8 |
| `internal/cachectl` | Factory di plugin puro (`NoStore`, `MaxAge`) che imposta `Cache-Control` via `c.ResponseHeader()` (non è un modulo) | 9 |
| `internal/status` | Modulo dell'app con route propria `GET /status` e lifecycle `Setup`/`Start`/`Stop` | 10 |
| `todos_test.go` | `app.Call` / `app.CallVoid` / `app.CallStream` per i comandi da soli, `s.Build()` + `b.Handler()` per le op montate | 15 |
| `plan.txt` | L'uscita attesa di `todoapp --plan`, in forma abbreviata | 14 |
| `.mcp.json` | La voce per un client MCP su stdio | 4 |

## Le op

| Op | HTTP | CLI | MCP | Cron | Plugin oltre a quelli dell'app |
| --- | --- | --- | --- | --- | --- |
| `todos.list` | `GET /todos` | sì | sì | | rate limit, cachectl, session, org, need(read) |
| `todos.get` | `GET /todos/{id}` | sì | sì | | rate limit, cachectl, session, org, need(read) |
| `todos.create` | `POST /todos` | sì | sì | | rate limit, cachectl, session, org, need(write) |
| `todos.quick` | `POST /todos/quick` (form -> 303) | | | | rate limit, cachectl, session, org, need(write) |
| `todos.update` | `PATCH /todos/{id}` | sì | sì | | rate limit, cachectl, session, org, need(write) |
| `todos.delete` | `DELETE /todos/{id}` | con conferma | con conferma | | rate limit, cachectl, session, org, need(write) |
| `todos.export` | `GET /todos/export` (NDJSON) | sì | | | rate limit, cachectl, session, org, need(admin) |
| `todos.import` | `POST /todos/import` (200) | sì (stdin) | | | rate limit, cachectl, session, org, need(admin) |
| `hooks.github` | `POST /hooks/github` | | | | nessuno |
| `jobs.remind` | | | | `0 8 * * *` | nessuno |
| `jobs.purge` | | con conferma | | `0 3 * * *` | nessuno |

Moduli del server: `observability` e `openapi` (da `github.com/gowuwu/contrib/...`, ognuno con proprio `go.mod`), più il modulo locale `status` (`GET /status`).
Plugin globali dell'app: tracing di `observability`, `security.Headers` (su HTTP), `reqid` e `slowlog`.

## Come si usa

```txt
todoapp serve                                   # HTTP su :8080, metriche su :9090
todoapp cron                                    # scheduler cron separato
TODOAPP_TOKEN=alice-token todoapp todos list --status open --limit 5
TODOAPP_TOKEN=alice-token todoapp todos create --title "Buy milk"
TODOAPP_TOKEN=alice-token todoapp todos update t000001 --status done
TODOAPP_TOKEN=alice-token todoapp todos update t000001 --clear-note
TODOAPP_TOKEN=alice-token todoapp todos delete t000001     # chiede y/N
TODOAPP_TOKEN=root-token  todoapp todos export > backup.ndjson
TODOAPP_TOKEN=root-token  todoapp todos import < todos.csv
todoapp jobs purge --yes
TODOAPP_MCP_SECRET=dev-secret todoapp mcp       # MCP su stdio
todoapp --plan --check                          # in CI
```

```txt
curl -H 'Authorization: Bearer alice-token' localhost:8080/todos?status=open
curl -X PATCH -H 'Authorization: Bearer alice-token' \
     -d '{"note": null}' localhost:8080/todos/t000001          # cancella la nota
```

Token di prova in `auth.go`: `alice` e `bob` sono member di `acme`, `vera` è viewer, `root` è admin, `tina` sta in `tiny` (piano free), `gus` in `gone` (org sospesa).

## Dove l'esempio tocca `OPEN_QUESTIONS.md`

Il codice non ha commenti, quindi i punti ancora aperti sono elencati qui:

- **#1** gli errori si ripetono a mano in ogni `Doc.Errors` (`main.go`), e i valori di `Status` si ripetono nei tag `oneof=open done` (`todos.go`).
- **#2** `GitHubHook` legge due header come `string`, il caso più semplice (`hooks.go`).
- **#3** `orgOf` ricava l'org da `User.Org` (dal token); il caso multi-tenant da path (`GET /orgs/{orgId}/todos`) resta aperto.
- **#4** `main.go` usa gli shorthand HTTP (`app.Get`/`Post`/`Patch`) + `app.Handle`/`HandleVoid`/`HandleStream` per avere type-safety a compile-time.
