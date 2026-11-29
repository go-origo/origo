# Prototipo di gowuwu

Questo è un abbozzo usa e getta. Serve a provare che il design di [IDEADX-improved.md](../IDEADX-improved.md) compila e funziona. **Non è il framework** e non va usato in produzione.

Serve Go 1.27. Non ci sono dipendenze esterne.

```sh
./test.sh           # go vet e tutti i test, con -race
go run ./hello      # un comando senza canali
cd app && go run .  # l'app di prova, su $PORT o :8080
```

## Cosa c'è

| Cartella | Cosa contiene |
| --- | --- |
| `gowuwu/` | il core, che non importa pacchetti `net` |
| `gowuwu/web`, `cli`, `mcp`, `cron` | i canali ufficiali, scritti solo con l'API pubblica |
| `example/` | i file Go completi del documento, uguali al testo, e i loro test |
| `app/` | un'app più grande con tutti i canali. I token di prova sono `ada` e `bob` |
| `auth/`, `lang/`, `timeout/`, `zone/` | estensioni di esempio |
| `topic/`, `trpc/` | canali di esempio. `trpc` è una versione minima |
| `trpchttp/`, `trpcapp/` | un canale tRPC più completo, scritto con la sola API pubblica, e la sua app |
| `layouts/`, `cycle/` | dove mettere `App` e `Ctx`. `cycle` non compila di proposito: mostra l'import ciclico |
| `direct/` | prova di una chiamata dal codice fatta come canale |
| `calls/`, `identity/`, `compile/`, `attack/`, `shop/`, `todo/` | soprattutto test: chiamate, istanze, errori di compilazione, regole e casi limite |
| `hello/`, `audit/` | un piccolo esempio e un pacchetto riutilizzabile che non conosce `App` |

Nel prototipo i canali ufficiali stanno ancora nel modulo del core. Nel design sono pacchetti a parte.

## Cosa manca

- **MCP** risponde solo a `tools/list` e `tools/call`.
- **Cron** controlla gli orari come `0 3 * * *` ma non li esegue. Funziona solo `@every 1m`.
- **Validazione:** solo `required`, `min`, `max` e `omitempty`, senza go-playground.
- **tRPC** (`trpchttp`): mancano per esempio WebSocket e transformer. I nomi degli eventi SSE sono da verificare sulla documentazione ufficiale.
- **`web`:** mancano XML, HTML, upload multipart e risposte con redirect, file e header dall'output dei comandi.
- **Schemi:** alcuni non corrispondono al JSON: puntatori `nil`, `[]byte` e campi obbligatori nelle struct annidate.

## Limiti noti

- `app.Call` usa `unsafe` in un solo file, `gowuwu/identity.go`, per riconoscere l'istanza di un metodo. Dipende da dettagli di Go non documentati. Se non li riconosce, le chiamate ai metodi danno errore. Le istanze di struct vuote possono essere indistinguibili.
- Una normale chiamata Go come `todos.Create(c)` salta le regole. Con `context.Background()` un comando può ancora chiamarne un altro, che esegue le proprie regole. Una ricorsione attraverso nuove goroutine può esaurire la memoria.
- Se un `MustUser` fallisce in una goroutine, il suo errore annulla `c`, ma un comando che ignora `c` può continuare. Dentro `iter.Pull`, in un'altra goroutine, può ancora far terminare il programma.
- Se salvi `x := c.Ext()`, i metodi della catena compilano ma falliscono quando il comando gira: `x.Status(201)` dà 500.
- `/openapi.json` e gli handler aggiunti con `Mount` non sono protetti dai `Wrap`. I comandi che `Mount` esegue invece sì. Per proteggere gli endpoint si usa `Middleware`.
- Un `ID` mancante fuori da HTTP diventa `0`, se il campo non ha `validate:"required"`.
