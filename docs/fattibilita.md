# Fattibilità: IDEADX-improved con l'HTTP tipato

Il design che si legge in `examples/bank` si può costruire in Go, e buona parte esiste già. Il prototipo di Orlando in `prototype/` copre il core di IDEADX-improved in circa 3.500 righe senza dipendenze, e il 29 novembre 2026 `./test.sh` passa (vet più test con `-race`, 14 pacchetti). Quello che manca è l'output tipato, che è il pezzo facile. I pezzi lunghi sono altri: schemi OpenAPI che corrispondano al JSON byte per byte, MCP completo e la chiamata `app.Call` che oggi si regge su `unsafe`.

## Cosa è già provato

| Prova | Dove | Cosa dimostra |
| --- | --- | --- |
| Prototipo di Orlando, test verdi con `-race` | `prototype/` | `App` con le estensioni embedded, la catena, `c.Ext()`, gruppi, `Wrap`, binding implicito, i canali web, CLI, MCP e cron di base, stream |
| Metodi generici (`cmd.Find[T]()`, `g.Config[T]()`) | provato a mano con go1.27.4 | compilano e girano con `go 1.27` nel `go.mod`. Con `go 1.26` il compilatore li rifiuta |
| La catena tra estensioni diverse (`a.Post("/x").SignedIn()`) | stessa prova | due estensioni embedded che restituiscono `*App` si concatenano senza conflitti |
| Errori dai tipi, varianti A e B | `prototypes/errtypes` (branch `v0.1`) | spec identico tra A e B, runtime che corrisponde allo spec in 17 passi HTTP, test che fallisce se si toglie una dichiarazione o se si cammina l'output |
| DX dell'HTTP tipato | `examples/bank` | il codice si scrive senza `.Status` né `.Errors` alla registrazione. Non compila: è solo la forma |

## Pezzo per pezzo

| Pezzo | Come si fa in Go | Stato | Rischio |
| --- | --- | --- | --- |
| Firma `func(*Ctx[In]) (Out, error)` | `reflect` sulla firma. I generici a runtime sono già istanziati | fatto | basso |
| `App` con estensioni embedded, catena, `c.Ext()` | tipi generici sul tipo che li contiene, puntatore al proprietario impostato da `NewApp` | fatto | basso. Gli errori del compilatore sono brutti da leggere, e `x := c.Ext()` salvato in una variabile compila ma fallisce a runtime |
| Binding implicito con i tag come override | `reflect` sui campi al build, poi un piano di binding in cache | fatto | basso |
| Output tipato: `Status` con tag, header, `Set-Cookie`, `Body []byte` | stessa tecnica dell'input, applicata all'output. Il punto da toccare è la scrittura della risposta in `web/http.go` (righe 100-115) | da fare | basso. Qualche centinaio di righe |
| Status fuori dal tag | confronto con la lista al momento della scrittura: panic in dev, 500 in prod | da fare | basso |
| Errori dai tipi | walker in `errtypes/gowuwu/collect.go`, da portare nel core che usa `Kind` | prototipo a parte | basso |
| Errori-struct con `Unwrap()` | `errors.As` verso l'errore del framework. Funziona sul valore zero, quindi anche al build | provato in `errtypes` | basso |
| Validazione go-playground | la libreria fa la validazione. Il lavoro è tradurre i tag in JSON Schema (`max`, `oneof`, `uuid`, `datetime`) e fermare l'avvio sui tag che non si sanno tradurre | il prototipo ha solo `required`, `min`, `max`, `omitempty` | medio |
| Schemi OpenAPI | dai tipi Go, compresi `TextMarshaler`, puntatori, `[]byte`, struct annidate, generici | parziale. Orlando segnala schemi sbagliati per `nil`, `[]byte` e i `required` annidati | medio. Coda lunga di casi limite |
| CLI | flag dai campi, posizionali, help, tabelle, cookie jar su file, conferma | base in 171 righe | medio |
| MCP | tool dai comandi, `outputSchema`, jar per sessione MCP, elicitation per `.Confirm` | solo `tools/list` e `tools/call` | alto. Lo spec cambia spesso e le elicitation non sono supportate da tutti i client |
| Stream | `iter.Seq2`, NDJSON o SSE | fatto in web | basso. Su MCP non diventa un tool |
| Lifecycle delle estensioni | `Init` con stop in ordine inverso, drain allo shutdown (OPEN_QUESTIONS #4) | solo il design | medio |
| `app.Call` | oggi riconosce l'istanza di un metodo con `unsafe` in `gowuwu/identity.go` | fatto, fragile | alto |
| Nome del comando | `runtime.FuncForPC` sul method value, tolto il suffisso `-fm` | fatto | medio. Closure e funzioni anonime danno nomi come `func1` e vanno nominate a mano |
| Dimensione del binario | type assertion verso interfacce note, mai `MethodByName` | regola nota | basso |
| Prestazioni | la reflection pesante gira al build. Per richiesta restano `reflect.Call`, il binding in cache e il JSON | non misurato | basso. Da misurare prima di dirlo ad alta voce |

## I rischi veri, in ordine

**1. `app.Call` con `unsafe`.** Il README del prototipo lo dice chiaro: dipende da dettagli di Go non documentati, e una versione nuova del compilatore lo può rompere senza preavviso. Esiste un'uscita senza magia. `Add` restituisce un handle e la chiamata passa da lì (`create := app.Add(todos.Create)`, poi `create.Call(ctx, in)`). Si perde la comodità di chiamare per method value, e in cambio non resta niente di non documentato.

**2. Schemi che corrispondono al JSON.** Ogni differenza tra lo schema e il JSON vero si trasforma in un client generato che si rompe. È lavoro senza idee nuove, ma lungo. L'unica difesa è un test che serializza valori veri e li valida contro lo schema generato, lo stesso trucco usato in `errtypes` per gli status.

**3. MCP.** Tenere un jar per sessione richiede un aggancio all'id di sessione del trasporto streamable HTTP. Per `.Confirm` servono le elicitation dal lato client. Nessuna delle due cose è verificata. Usare l'SDK ufficiale vuol dire una dipendenza in più, scriverlo a mano vuol dire inseguire lo spec. Prima di promettere il login su MCP serve una prova vera.

**4. Go 1.27 obbligatorio.** I metodi generici sono il cuore della DX (`c.Find[Config]()`, `cmd.Find[signedIn]()`). Chi è fermo a 1.26 non può usare gowuwu, e chi scrive estensioni deve conoscere una feature che ha pochi mesi.

**5. Il perimetro.** Quattro canali, estensioni, lifecycle, OpenAPI, CLI curata e MCP sono tanti per due persone. Il rischio più concreto è finire con quattro canali a metà.

## Quanto costa arrivare a una prima versione usabile

La stima parte dal prototipo di Orlando ed è in settimane-persona. È una stima a occhio, utile solo per l'ordine di grandezza.

| Lavoro | Settimane |
| --- | --- |
| Output tipato, errori dai tipi ed errori-struct nel core | 1 |
| OpenAPI corretto, go-playground con la traduzione dei tag, test schema contro JSON | 2-3 |
| CLI completa: flag, help, tabelle, cookie jar, conferma, completion | 2 |
| MCP sull'SDK ufficiale: sessioni, `outputSchema`, elicitation | 2-3 |
| Lifecycle e shutdown | 1 |
| `app.Call` senza `unsafe` | 1 |
| Documentazione, esempi, test di regressione | 2 |
| **Totale** | **11-13** |

Per una persona sono circa tre mesi, per due sei-otto settimane, perché CLI e MCP si possono fare in parallelo.

## Cosa provare per primo

L'ordine segue il rischio. Ogni passo può dare una risposta negativa prima che ci si investa troppo.

1. **Output tipato nel prototipo di Orlando**, con un pezzo della banca: login con cookie, `Opened` con 201 e `Location`, bonifico con 201/200/202. Pochi giorni, e conferma che la parte nuova di questo design si innesta sul core esistente.
2. **`app.Call` con un handle al posto di `identity.go`.** Va deciso presto, perché cambia l'API pubblica.
3. **Login su MCP con l'SDK ufficiale**, con il jar per sessione. Se l'aggancio alla sessione non c'è, si decide subito che i comandi con cookie non vanno su MCP.
4. **Spec della banca dentro un validatore** (Redocly, come già fatto per `errtypes`) più il test schema contro JSON.

## Verdetto

Si può fare. In Go c'è tutto quello che serve, compresi i metodi generici che il design dava per scontati, e il core gira già. L'HTTP tipato è un'aggiunta piccola sopra il prototipo. Il lavoro vero sta nella coda lunga degli schemi e in MCP. Il rischio tecnico più serio è `app.Call`, che oggi si regge su dettagli interni del compilatore.
