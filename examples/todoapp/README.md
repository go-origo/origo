# todoapp

L'app di todo di `IDEADX.md`, scritta per intero e divisa in file. Serve per vedere tutto il framework in un colpo solo.

Il codice non compila, perché gowuwu non esiste ancora. Le parti in Go puro (`store.go`, `model.go`, `auth.go`, `config.go`) invece girano.

## I file

| File | Cosa contiene | Sezioni di IDEADX |
| --- | --- | --- |
| `main.go` | Solo il cablaggio: canali, moduli, plugin, gruppi e op. È l'unico file che sa dove gira un comando | 2, 3, 10, 11, 12 |
| `config.go` | La config dall'ambiente. Il framework non legge config | |
| `model.go` | `User`, `Org`, `Todo` e l'enum `Status` | 1 |
| `errors.go` | Tutti i problem dell'app, compreso uno tipato (`ErrTooMany` con `Quota`) | 6 |
| `perms.go` | Permessi, ruoli e regole sulle righe | 11 |
| `plugins.go` | `session` (Provide), `org` (Provide che dipende da User, più un Guard), `reqid` (valore con nome), `slowlog` (Around) | 9 |
| `auth.go` | `verify` con una tabella di token fissa | 9 |
| `todos.go` | CRUD: query, path, JSON, form, cookie, `*T`, `opt.Nullable`, `Validate`, regole sulle righe | 1, 5, 6, 7, 11 |
| `io.go` | Export con `iter.Seq2`, import CSV con `body:"raw"` e `plugin:"reqid.id"` | 13 |
| `hooks.go` | Webhook GitHub: header, body raw, nessuna sessione | 5, 9 |
| `jobs.go` | Il cron `remind` | 8 |
| `store.go` | Lo store in memoria (`DB`, `OpenDB`) | |
| `internal/cleanup` | Un modulo dell'app che dà il comando `Purge` e non registra op | 10 |
| `internal/cachectl` | Il modulo d'esempio di IDEADX, uguale | 10 |
| `todos_test.go` | `app.Call` per i comandi da soli, `s.Handler()` per le op montate | 15 |
| `plan.txt` | L'uscita attesa di `todoapp --plan`, in forma abbreviata | 14 |
| `.mcp.json` | La voce per un client MCP su stdio | 4 |

## Le op

| Op | HTTP | CLI | MCP | Cron | Plugin oltre a quelli dell'app |
| --- | --- | --- | --- | --- | --- |
| `todos.list` | `GET /todos` | sì | sì | | session, org, need(read) |
| `todos.get` | `GET /todos/{id}` | sì | sì | | session, org, need(read) |
| `todos.create` | `POST /todos` | sì | sì | | session, org, need(write) |
| `todos.quick` | `POST /todos/quick` (form) | | | | session, org, need(write) |
| `todos.update` | `PATCH /todos/{id}` | sì | sì | | session, org, need(write) |
| `todos.delete` | `DELETE /todos/{id}` | con conferma | con conferma | | session, org, need(write) |
| `todos.export` | `GET /todos/export` | sì | | | session, org, need(admin) |
| `todos.import` | `POST /todos/import` | sì (stdin) | | | session, org, need(admin) |
| `hooks.github` | `POST /hooks/github` | | | | nessuno |
| `jobs.remind` | | | | `0 8 * * *` | nessuno |
| `jobs.purge` | | con conferma | | `0 3 * * *` | nessuno |

I plugin dell'app, su ogni op: i moduli `observability`, `security`, `cachectl` e poi `reqid` e `slowlog`.

## Come si usa

```txt
todoapp serve                                   # HTTP su :8080, metriche su :9090
TODOAPP_TOKEN=alice-token todoapp todos list --status open --limit 5
TODOAPP_TOKEN=alice-token todoapp todos create --title "Buy milk"
TODOAPP_TOKEN=alice-token todoapp todos update t000001 --status done
TODOAPP_TOKEN=alice-token todoapp todos delete t000001     # chiede y/N
TODOAPP_TOKEN=root-token  todoapp todos export > backup.jsonl
TODOAPP_TOKEN=root-token  todoapp todos import < todos.csv
todoapp jobs purge --yes
todoapp mcp                                     # MCP su stdio
todoapp --plan --check                          # in CI
```

```txt
curl -H 'Authorization: Bearer alice-token' localhost:8080/todos?status=open
curl -X PATCH -H 'Authorization: Bearer alice-token' \
     -d '{"note": null}' localhost:8080/todos/t000001          # cancella la nota
```

Token di prova in `auth.go`: `alice` e `bob` sono member di `acme`, `vera` è viewer, `root` è admin, `tina` sta in `tiny` (piano free), `gus` in `gone` (org sospesa).

## Cosa l'esempio inventa

Sono cose che IDEADX non dice. Le ho scritte in un modo per far quadrare l'esempio:

- `app.Guard` con un valore di plugin come argomento (`func(c *app.Context, o Org) error`), come fa già `app.Provide`;
- `app.ProvideNamed("id", f)` per dare un valore con nome, quello che un input chiede con `plugin:"reqid.id"`;
- i metodi di `opt.Nullable`: `IsNull()`, `IsSet()`, `Value()`;
- `app.Call` restituisce un errore su cui `errors.Is(err, ErrNotFound)` funziona anche dopo `.Detail(...)`;
- il formato di `plan.txt` con `!` per le conferme e la riga `cli:`.

## Dove l'esempio tocca `OPEN_QUESTIONS.md`

Il codice non ha commenti, quindi i punti aperti sono elencati qui:

- **#1** `UpdateTodo.Title` è `*string`: con `"title": null` non succede niente e la risposta è 200 (`todos.go`).
- **#2** gli errori si ripetono a mano in ogni `Doc.Errors` (`main.go`), e i valori di `Status` si ripetono nei tag `oneof=open done` (`todos.go`).
- **#3** `GitHubHook` legge due header come `string`, il caso più semplice. IDEADX non dice altro (`hooks.go`).
- **#4** `todos.delete` chiede conferma su MCP, quindi la conferma firmata si può riusare finché non scade.
- **#5** in `s.Modules`, `observability` sta prima di `security`, così il tracing vede anche i 429 del rate limit (`main.go`).
- **#6** `hooks.github` non ha `session`, ma si tiene il rate limit di `security`. E `cachectl.Headers` è un campo esportato che `Setup` installa comunque ovunque (`internal/cachectl`).
