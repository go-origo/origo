# Concetti

Ogni concetto presente o citato in `IDEADX.md` e in `IDEADX-orlando.md`, con un riassunto e il punto in cui compare.

- **Concordi:** il concetto c'è in entrambi i design. Quando la forma è diversa, la colonna «Differenze» dice come.
- **Solo `IDEADX.md`** e **Solo `IDEADX-orlando.md`:** il concetto c'è in un design solo.

Ogni riga ha i link alle sezioni in cui compare il concetto. Nella colonna «Differenze», «IDEADX» è `IDEADX.md` e «Orlando» è `IDEADX-orlando.md`. Le note `@akiidjk` in `IDEADX-orlando.md` non contano: sono risposte, non parte del design.

## Concordi

### Comandi

| Concetto | Cosa è | `IDEADX.md` | `IDEADX-orlando.md` | Differenze |
| --- | --- | --- | --- | --- |
| Forma del comando | `func(c *Ctx[In]) (Out, error)`. `c` è anche un `context.Context` | [1. Primo comando](IDEADX.md#1-il-primo-comando) | [Intro](IDEADX-orlando.md#gowuwu), [1. Comandi](IDEADX-orlando.md#1-i-comandi) | In IDEADX è una funzione o un metodo qualsiasi. In Orlando è un metodo di un'interfaccia |
| Core senza canali | Il core ha comandi, estensioni, validazione ed errori. HTTP, CLI, MCP e cron sono estensioni | [Intro](IDEADX.md#questo-file), [5. Estensioni e canali](IDEADX.md#5-estensioni-e-canali) | [5. Una sola App](IDEADX-orlando.md#5-una-sola-app), [6. Estensioni](IDEADX-orlando.md#6-estensioni) | |
| `Add` | Registra un comando senza esporlo | [1. Primo comando](IDEADX.md#1-il-primo-comando), [5. Estensioni e canali](IDEADX.md#5-estensioni-e-canali) | [1. Comandi](IDEADX-orlando.md#1-i-comandi) | IDEADX: `app.Add(todos.Create)`, con l'istanza. Orlando: `a.Add(todos.TodoCommands.Create)`, con l'interfaccia |
| `Call` | Esegue un comando dal codice, con regole e validazione. È tipizzato e restituisce l'errore originale | [2. Call](IDEADX.md#2-chiamare-un-comando-dal-codice) | [1. Comandi](IDEADX-orlando.md#1-i-comandi) | IDEADX: serve la stessa istanza, e con più istanze può essere ambiguo. Orlando: trova il comando dal contratto |
| Un comando non chiama un altro comando | `Call` dal context di un comando è un errore. Il codice in comune va in una funzione normale | [2. Call](IDEADX.md#2-chiamare-un-comando-dal-codice) | [1. Comandi](IDEADX-orlando.md#1-i-comandi) | |
| `Command` | Ritrova un comando già aggiunto, per collegarlo ai canali | [5. Estensioni e canali](IDEADX.md#5-estensioni-e-canali) | [1. Comandi](IDEADX-orlando.md#1-i-comandi), [6. Estensioni](IDEADX-orlando.md#6-estensioni) | IDEADX: con una stringa, `"todos.reindex"`. Orlando: tipizzato, `auth.SessionCommands.SignIn` |
| Nome pubblico | Si ricava dal codice | [1. Primo comando](IDEADX.md#1-il-primo-comando), [13. Test](IDEADX.md#13-test) | [1. Comandi](IDEADX-orlando.md#1-i-comandi), [8. Da decidere](IDEADX-orlando.md#8-da-decidere-o-provare) | IDEADX: dal metodo (`todos.cleanup`), con override `.Name`. Orlando: dall'interfaccia senza `Commands` (`todo.create`) |
| `NoInput` / `NoOutput` | Comando senza input o senza output | [1. Primo comando](IDEADX.md#1-il-primo-comando), [3. Input e output](IDEADX.md#3-input-e-output) | [1. Comandi](IDEADX-orlando.md#1-i-comandi) | |
| Dipendenze nei campi | Le dipendenze di un comando sono i campi della struct che lo implementa | [1. Primo comando](IDEADX.md#1-il-primo-comando) | [1. Comandi](IDEADX-orlando.md#1-i-comandi) | IDEADX: `Todos{db}`. Orlando: `Service{db}`, dietro un'interfaccia |
| `App` e `Ctx` in un package a parte | `app/app.go` contiene `App` e `Ctx`, così gli import non diventano ciclici | [11. Metodi delle estensioni](IDEADX.md#11-aggiungere-metodi-alla-catena-e-al-comando) | [1. Comandi](IDEADX-orlando.md#1-i-comandi) | |
| `Ctx` dell'app | `type Ctx[In any] = gowuwu.AppCtx[App, In]`, con `c.Ext()` per i metodi delle estensioni | [11. Metodi delle estensioni](IDEADX.md#11-aggiungere-metodi-alla-catena-e-al-comando) | [5. Una sola App](IDEADX-orlando.md#5-una-sola-app), [6. Estensioni](IDEADX-orlando.md#6-estensioni) | |

### Input e validazione

| Concetto | Cosa è | `IDEADX.md` | `IDEADX-orlando.md` | Differenze |
| --- | --- | --- | --- | --- |
| Binding HTTP | Un campo con il nome di un `{parametro}` arriva dal path. Gli altri arrivano dalla query con GET e DELETE, dal body con POST, PUT e PATCH | [8. HTTP](IDEADX.md#8-http) | [1. Comandi](IDEADX-orlando.md#1-i-comandi) | |
| Tag di sorgente | `path`, `query`, `header`, `cookie`, `body` | [8. HTTP](IDEADX.md#8-http) | [1. Comandi](IDEADX-orlando.md#1-i-comandi) | |
| Campi `header` su CLI e MCP | Diventano opzioni e parametri, per esempio `--idempotency-key` | [8. HTTP](IDEADX.md#8-http) | [6. Estensioni](IDEADX-orlando.md#6-estensioni) | In Orlando, `header` e `cookie` di una regola arrivano solo dal canale |
| Validazione | Tag di `go-playground/validator`, `InTransform` prima e `Validate` dopo. L'errore elenca i campi sbagliati | [4. Errori](IDEADX.md#4-errori-e-validazione) | [1. Comandi](IDEADX-orlando.md#1-i-comandi) | |
| Ordine dell'input | Binding, metodo del canale, `InTransform`, validazione | [8. HTTP](IDEADX.md#8-http) | [4. Metodo per canale](IDEADX-orlando.md#4-un-metodo-per-canale) | Orlando aggiunge la conferma dopo la validazione |

### Output

| Concetto | Cosa è | `IDEADX.md` | `IDEADX-orlando.md` | Differenze |
| --- | --- | --- | --- | --- |
| Output come risposta | Una struct con status, header e cookie, oltre al risultato | [3. Input e output](IDEADX.md#3-input-e-output), [8. HTTP](IDEADX.md#8-http) | [3. Output](IDEADX-orlando.md#3-output) | IDEADX: il risultato sta nel campo `Body`. Orlando: i campi senza tag sono il body |
| Tag `status` | Elenca gli status possibili. Zero vuol dire il primo, e il comando può sceglierne un altro (`Saved`) | [8. HTTP](IDEADX.md#8-http) | [3. Output](IDEADX-orlando.md#3-output) | |
| Tag `header` e `default` | Un header della risposta, con un valore di default | [8. HTTP](IDEADX.md#8-http) | [3. Output](IDEADX-orlando.md#3-output) | |
| Cookie | `http.Cookie` con `header:"Set-Cookie"` | [8. HTTP](IDEADX.md#8-http) | [3. Output](IDEADX-orlando.md#3-output) | |
| Corpo grezzo | Un CSV o dei byte, con `Content-Type` | [8. HTTP](IDEADX.md#8-http) | [3. Output](IDEADX-orlando.md#3-output) | IDEADX: `Body []byte`. Orlando: `body:"*"` |
| Status fuori dal tag | Non arriva al client così com'è | [8. HTTP](IDEADX.md#8-http) | [3. Output](IDEADX-orlando.md#3-output) | IDEADX: panic in sviluppo, 500 in produzione. Orlando: sempre 500 |
| `Created` + `Location` | Il 201 con l'indirizzo della todo | [8. HTTP](IDEADX.md#8-http), [14. Tutto insieme](IDEADX.md#14-tutto-insieme) | [1. Comandi](IDEADX-orlando.md#1-i-comandi), [8. Da decidere](IDEADX-orlando.md#8-da-decidere-o-provare) | Orlando fa notare che il path è ripetuto |
| Stream | Più risultati, uno alla volta | [3. Input e output](IDEADX.md#3-input-e-output), [8. HTTP](IDEADX.md#8-http) | [6. Estensioni](IDEADX-orlando.md#6-estensioni), [8. Da decidere](IDEADX-orlando.md#8-da-decidere-o-provare) | IDEADX lo descrive (`Stream[T]`, JSON per riga, SSE). Orlando lo cita solo: `l.Run` riceve ogni elemento, e gli stream non sono stati provati |

### Errori

| Concetto | Cosa è | `IDEADX.md` | `IDEADX-orlando.md` | Differenze |
| --- | --- | --- | --- | --- |
| Shortcut degli errori | `Invalid`, `Unauthenticated`, `Forbidden`, `NotFound`, `Conflict`, `Limited`, `Unavailable`, `Timeout` | [4. Errori](IDEADX.md#4-errori-e-validazione) | [2. Errori](IDEADX-orlando.md#2-errori) | IDEADX: solo il messaggio. Orlando: codice e messaggio |
| Errore con dei dati | Una struct, con `Unwrap` che dice quale errore è. I campi vanno nella risposta | [4. Errori](IDEADX.md#4-errori-e-validazione) | [2. Errori](IDEADX-orlando.md#2-errori) | Nella sintassi alternativa di Orlando, l'errore incorpora `gowuwu.Limited[T]` invece di usare `Unwrap` |
| `errors.Is` | Funziona sugli errori del framework | [4. Errori](IDEADX.md#4-errori-e-validazione) | [2. Errori](IDEADX-orlando.md#2-errori) | |
| Status non standard | Un errore con uno status come 402 | [8. HTTP](IDEADX.md#8-http) | [2. Errori](IDEADX-orlando.md#2-errori) | IDEADX: `.With(web.Status(402))`. Orlando: `NewError(402, ...)` oppure `Fail[T]` con `status:"402"` |
| Errori delle regole | Quello di `.SignedIn()` si documenta da solo | [4. Errori](IDEADX.md#4-errori-e-validazione), [11. Metodi delle estensioni](IDEADX.md#11-aggiungere-metodi-alla-catena-e-al-comando) | [2. Errori](IDEADX-orlando.md#2-errori), [6. Estensioni](IDEADX-orlando.md#6-estensioni) | |
| Errori non dichiarati | Il client riceve un 500 generico | [4. Errori](IDEADX.md#4-errori-e-validazione) | [2. Errori](IDEADX-orlando.md#2-errori) | Orlando aggiunge un log che dice quale errore manca |
| Problem JSON | Gli errori escono come `application/problem+json` | [8. HTTP](IDEADX.md#8-http) | [2. Errori](IDEADX-orlando.md#2-errori) | |
| Errori in OpenAPI | Ogni comando mostra i suoi errori | [4. Errori](IDEADX.md#4-errori-e-validazione), [8. HTTP](IDEADX.md#8-http) | [2. Errori](IDEADX-orlando.md#2-errori) | IDEADX: dai tipi di input. Orlando: dal comando, con la sintassi ancora da decidere |

### Metodi per canale

| Concetto | Cosa è | `IDEADX.md` | `IDEADX-orlando.md` | Differenze |
| --- | --- | --- | --- | --- |
| Metodo per canale sull'input | `HTTP(*web.Request)`, `CLI(*cli.Args)`, `MCP(...)` per i casi che i tag non coprono | [8. HTTP](IDEADX.md#8-http), [9. CLI, MCP e cron](IDEADX.md#9-cli-mcp-e-cron) | [4. Metodo per canale](IDEADX-orlando.md#4-un-metodo-per-canale) | |
| Metodi sull'output | `HTTP(*web.Response)`, `CLI(*cli.Output)`, `MCP(*mcp.Result)` | [8. HTTP](IDEADX.md#8-http), [9. CLI, MCP e cron](IDEADX.md#9-cli-mcp-e-cron) | [8. Da decidere](IDEADX-orlando.md#8-da-decidere-o-provare) | IDEADX li descrive. Orlando li elenca come mancanti |
| Conferma | Prima di un comando distruttivo, con `--yes` sulla CLI | [7. Gruppi](IDEADX.md#7-gruppi), [9. CLI, MCP e cron](IDEADX.md#9-cli-mcp-e-cron) | [4. Metodo per canale](IDEADX-orlando.md#4-un-metodo-per-canale) | IDEADX: `.Confirm("...")` nella catena. Orlando: `a.Confirm(...)` nel metodo `CLI()` dell'input |

### App, gruppi ed estensioni

| Concetto | Cosa è | `IDEADX.md` | `IDEADX-orlando.md` | Differenze |
| --- | --- | --- | --- | --- |
| Tipo `App` dell'utente | Una struct con una riga per ogni estensione. Se una riga manca, i suoi metodi non compilano | [5. Estensioni e canali](IDEADX.md#5-estensioni-e-canali) | [5. Una sola App](IDEADX-orlando.md#5-una-sola-app) | Il tipo da incorporare: IDEADX `gowuwu.App[App]`, Orlando `gowuwu.Core[App]` |
| `NewApp` con le configurazioni | `gowuwu.NewApp[App](web.Config{...}, auth.Config{...})` | [5. Estensioni e canali](IDEADX.md#5-estensioni-e-canali), [6. Configurazione](IDEADX.md#6-configurare-le-estensioni) | [1. Comandi](IDEADX-orlando.md#1-i-comandi) | |
| `Config[T]()` e `Fail` | Un'estensione legge la sua configurazione e blocca l'avvio se manca | [6. Configurazione](IDEADX.md#6-configurare-le-estensioni), [11. Metodi delle estensioni](IDEADX.md#11-aggiungere-metodi-alla-catena-e-al-comando) | [6. Estensioni](IDEADX-orlando.md#6-estensioni) | |
| Gruppo | Quello che metti su un gruppo vale per lui e per chi sta sotto, mai per chi sta sopra o accanto | [7. Gruppi](IDEADX.md#7-gruppi) | [5. Una sola App](IDEADX-orlando.md#5-una-sola-app) | IDEADX: `Group()`, un insieme di comandi. Orlando: `Branch()`, un'altra `App` sotto questa |
| `.Path` | Prefisso dei path di un gruppo | [7. Gruppi](IDEADX.md#7-gruppi) | [5. Una sola App](IDEADX-orlando.md#5-una-sola-app) | |
| Estensione come funzione | Una funzione che riceve un gruppo o un'`App`, aggiunta con `Use` | [10. Estensioni](IDEADX.md#10-scrivere-unestensione) | [6. Estensioni](IDEADX-orlando.md#6-estensioni) | IDEADX riceve `*gowuwu.Group`. Orlando riceve `*gowuwu.App` o una sua `App` |
| `Ext[S]` | Aggiunge metodi alla catena (receiver puntatore) e a `c.Ext()` (receiver valore) | [11. Metodi delle estensioni](IDEADX.md#11-aggiungere-metodi-alla-catena-e-al-comando) | [6. Estensioni](IDEADX-orlando.md#6-estensioni) | |
| Hook automatico | Un'estensione in `App` parte da sola | [11. Metodi delle estensioni](IDEADX.md#11-aggiungere-metodi-alla-catena-e-al-comando) | [6. Estensioni](IDEADX-orlando.md#6-estensioni) | IDEADX: `Extend(*gowuwu.Group)`. Orlando: `Setup(*gowuwu.App)` |
| Regola (`Wrap` + `Next`) | Codice intorno ai comandi, su ogni canale e con `Call` | [10. Estensioni](IDEADX.md#10-scrivere-unestensione) | [6. Estensioni](IDEADX-orlando.md#6-estensioni) | IDEADX: `Each` + `cmd.Wrap(func(c *gowuwu.Call, next))`. Orlando: `a.Wrap(func(c *Ctx[In], next), errori...)` |
| `Each` | Vede e modifica ogni comando prima dell'avvio | [10. Estensioni](IDEADX.md#10-scrivere-unestensione) | [6. Estensioni](IDEADX-orlando.md#6-estensioni) | |
| `Init` | Apre una risorsa e restituisce la sua chiusura | [10. Estensioni](IDEADX.md#10-scrivere-unestensione) | [6. Estensioni](IDEADX-orlando.md#6-estensioni), [7. Prototipo](IDEADX-orlando.md#7-cosa-è-stato-provato) | |
| `Start` | Gira insieme all'app | [10. Estensioni](IDEADX.md#10-scrivere-unestensione) | [6. Estensioni](IDEADX-orlando.md#6-estensioni), [7. Prototipo](IDEADX-orlando.md#7-cosa-è-stato-provato) | |
| `Set` / `Find` | Salva un'impostazione e la rilegge | [11. Metodi delle estensioni](IDEADX.md#11-aggiungere-metodi-alla-catena-e-al-comando) | [6. Estensioni](IDEADX-orlando.md#6-estensioni) | |
| `NewValue` | Un valore per chiamata, come l'utente | [11. Metodi delle estensioni](IDEADX.md#11-aggiungere-metodi-alla-catena-e-al-comando) | [6. Estensioni](IDEADX-orlando.md#6-estensioni) | IDEADX lo calcola in modo pigro da `c.Meta`. In Orlando lo imposta `.SignedIn()` |
| `auth` di esempio | `.SignedIn()`, `c.Ext().MustUser()`, `WithUser` per i test | [11. Metodi delle estensioni](IDEADX.md#11-aggiungere-metodi-alla-catena-e-al-comando) | [6. Estensioni](IDEADX-orlando.md#6-estensioni) | |

### Canali

| Concetto | Cosa è | `IDEADX.md` | `IDEADX-orlando.md` | Differenze |
| --- | --- | --- | --- | --- |
| Metodi HTTP | `.Get`, `.Post`, `.Put`, `.Patch`, `.Delete` | [8. HTTP](IDEADX.md#8-http) | [1. Comandi](IDEADX-orlando.md#1-i-comandi) | |
| `Handler`, `Handle`, `Mount` | Handler `net/http`, rotte proprie, endpoint di un altro canale | [8. HTTP](IDEADX.md#8-http) | [1. Comandi](IDEADX-orlando.md#1-i-comandi), [6. Estensioni](IDEADX-orlando.md#6-estensioni), [7. Prototipo](IDEADX-orlando.md#7-cosa-è-stato-provato) | |
| OpenAPI | Generato dal codice | [8. HTTP](IDEADX.md#8-http) | [2. Errori](IDEADX-orlando.md#2-errori), [7. Prototipo](IDEADX-orlando.md#7-cosa-è-stato-provato) | Orlando lo genera anche senza implementazione |
| CLI | `todoapp todo create`, con opzioni e argomenti. Un cookie non viene mai stampato | [9. CLI, MCP e cron](IDEADX.md#9-cli-mcp-e-cron) | [4. Metodo per canale](IDEADX-orlando.md#4-un-metodo-per-canale), [7. Prototipo](IDEADX-orlando.md#7-cosa-è-stato-provato) | |
| MCP via HTTP | Montato con `Mount` | [9. CLI, MCP e cron](IDEADX.md#9-cli-mcp-e-cron) | [6. Estensioni](IDEADX-orlando.md#6-estensioni), [7. Prototipo](IDEADX-orlando.md#7-cosa-è-stato-provato) | |
| Cron | Esegue un comando a orari fissi | [9. CLI, MCP e cron](IDEADX.md#9-cli-mcp-e-cron) | [7. Prototipo](IDEADX-orlando.md#7-cosa-è-stato-provato) | Orlando ha provato solo `@every` |
| Canale custom (`topic`) | Un canale scritto come un'estensione, che esegue un comando a ogni messaggio | [12. Canale custom](IDEADX.md#12-scrivere-un-canale) | [6. Estensioni](IDEADX-orlando.md#6-estensioni) | IDEADX: `Expose`, `Request{Read, Hook}`, `cmd.Run`. Orlando: `Link`, `Links`, `l.JSON`, `l.Run` |
| Hook del canale sull'input | Chiama il metodo del canale sull'input, prima di `InTransform` | [12. Canale custom](IDEADX.md#12-scrivere-un-canale) | [6. Estensioni](IDEADX-orlando.md#6-estensioni) | IDEADX: `Hook`. Orlando: `Prepare` |

### Lifecycle, test e Go

| Concetto | Cosa è | `IDEADX.md` | `IDEADX-orlando.md` | Differenze |
| --- | --- | --- | --- | --- |
| Lifecycle e spegnimento | Fasi dell'app e ordine di chiusura | [10. Estensioni](IDEADX.md#10-scrivere-unestensione) | [7. Prototipo](IDEADX-orlando.md#7-cosa-è-stato-provato), [8. Da decidere](IDEADX-orlando.md#8-da-decidere-o-provare) | IDEADX lo descrive tutto. Orlando dice solo che `Init` apre prima di `Start`, e lascia lo spegnimento da decidere |
| Test | Testare i comandi senza aprire porte | [13. Test](IDEADX.md#13-test) | [1. Comandi](IDEADX-orlando.md#1-i-comandi), [7. Prototipo](IDEADX-orlando.md#7-cosa-è-stato-provato) | IDEADX: `gowuwu.Test`, `webtest`. Orlando: un'implementazione finta passata a `Bind` |
| Go 1.27 | Serve per i metodi generici | [Intro](IDEADX.md#questo-file) | [7. Prototipo](IDEADX-orlando.md#7-cosa-è-stato-provato) | |

## Solo `IDEADX.md`

### Comandi e app

| Concetto | Cosa è | Dove |
| --- | --- | --- |
| `gowuwu.New()` e `web.New()` | Un'app senza dichiarare `App` | [1. Primo comando](IDEADX.md#1-il-primo-comando), [5. Estensioni e canali](IDEADX.md#5-estensioni-e-canali) |
| `Build()` | Controlla e blocca l'app. Restituisce tutti gli errori insieme, con file e riga | [1. Primo comando](IDEADX.md#1-il-primo-comando), [2. Call](IDEADX.md#2-chiamare-un-comando-dal-codice), [10. Estensioni](IDEADX.md#10-scrivere-unestensione) |
| Regole di `Call` sull'istanza | Receiver puntatore, funzioni anonime in una variabile, `admin.Call` se la stessa istanza è in più gruppi | [2. Call](IDEADX.md#2-chiamare-un-comando-dal-codice) |
| Principio «fatti nei tipi, scelte nella catena» | Status, header, cookie ed errori stanno nei tipi. Path, canali e regole stanno nella catena | [3. Input e output](IDEADX.md#3-input-e-output), [7. Gruppi](IDEADX.md#7-gruppi) |
| `.Timeout`, `.Doc`, `.Name` | Scelte di chi monta, nella catena | [6. Configurazione](IDEADX.md#6-configurare-le-estensioni), [7. Gruppi](IDEADX.md#7-gruppi), [8. HTTP](IDEADX.md#8-http) |
| Pacchetti `security` e `observability` | Pacchetti ufficiali oltre ai canali | [Intro](IDEADX.md#questo-file) |

### Input e output

| Concetto | Cosa è | Dove |
| --- | --- | --- |
| Nomi JSON | `DueAt` diventa `dueAt`. Il tag `json` cambia il nome anche per CLI e MCP | [3. Input e output](IDEADX.md#3-input-e-output) |
| Puntatori e campi sconosciuti | Un puntatore distingue un campo mancante. Un campo sconosciuto nel JSON è un errore | [3. Input e output](IDEADX.md#3-input-e-output) |
| `MarshalText` | Stessa forma testuale su tutti i canali | [3. Input e output](IDEADX.md#3-input-e-output) |
| Campo `Body` esplicito | Il risultato sta in `Body`, il resto descrive la risposta | [3. Input e output](IDEADX.md#3-input-e-output), [8. HTTP](IDEADX.md#8-http) |
| `gowuwu.Stream[T]` | È `iter.Seq2[T, error]`. Su HTTP JSON per riga o SSE, con gli errori a metà stream | [3. Input e output](IDEADX.md#3-input-e-output), [8. HTTP](IDEADX.md#8-http) |
| Nessun campo con un errore | Se il comando fallisce, nessun campo dell'output parte, cookie compresi | [8. HTTP](IDEADX.md#8-http) |
| `Authorization` e `Cookie` interi vietati | Non si leggono con un tag `header`: appartengono alle estensioni | [8. HTTP](IDEADX.md#8-http) |
| Conflitti di binding | Un `{parametro}` senza campo, o lo stesso input con sorgenti diverse, blocca l'avvio | [8. HTTP](IDEADX.md#8-http) |

### Errori

| Concetto | Cosa è | Dove |
| --- | --- | --- |
| `Errors()` sul tipo di input | Gli errori si dichiarano sul tipo a cui appartengono, come `TodoID` → 404. Si ereditano anche per embedding | [4. Errori](IDEADX.md#4-errori-e-validazione) |
| Ricerca ricorsiva | Il framework guarda input, campi e valori delle estensioni. L'output no | [4. Errori](IDEADX.md#4-errori-e-validazione) |
| `gowuwu.Errors[T]` | Registra gli errori di un tipo che non è tuo, come `uuid.UUID` | [4. Errori](IDEADX.md#4-errori-e-validazione) |
| `.With(web.Status(...))` | Unico modo per uno status non standard | [8. HTTP](IDEADX.md#8-http) |
| Tag di validazione non traducibile | Se non si traduce in JSON Schema, blocca l'avvio | [4. Errori](IDEADX.md#4-errori-e-validazione) |

### HTTP

| Concetto | Cosa è | Dove |
| --- | --- | --- |
| Tre regole dei metodi per canale | I tag dichiarano e il metodo riempie. Il metodo aggiunge e non sostituisce. L'ordine dell'input è fisso | [8. HTTP](IDEADX.md#8-http) |
| `web.Request` / `web.Response` | `RawBody`, `Header`, `SetCookie`, un `io.Writer` | [8. HTTP](IDEADX.md#8-http) |
| Firma del webhook in `HTTP()` | Esempio `Hook` che verifica la firma nel metodo del canale | [8. HTTP](IDEADX.md#8-http) |
| Configurazione di OpenAPI | `Title`, `Version`, `OpenAPI`, `NoOpenAPI`, `app.Spec()` | [8. HTTP](IDEADX.md#8-http) |
| `gowuwu.Stop` | Da un handler, risponde con lo stesso errore di un comando | [8. HTTP](IDEADX.md#8-http) |
| `g.Middleware` | Un middleware `net/http` su un gruppo | [8. HTTP](IDEADX.md#8-http) |

### CLI, MCP e cron

| Concetto | Cosa è | Dove |
| --- | --- | --- |
| Output della CLI | Tabella o chiave e valore, `--json`, `--headers`, exit code | [9. CLI, MCP e cron](IDEADX.md#9-cli-mcp-e-cron) |
| Cookie della CLI | File `cookies.json` con permessi 0600, `--cookie` per gli script | [9. CLI, MCP e cron](IDEADX.md#9-cli-mcp-e-cron) |
| `--meta` | Passa header come `Authorization` alla CLI | [9. CLI, MCP e cron](IDEADX.md#9-cli-mcp-e-cron) |
| `cli.Args` | `Piped()` e `Lines()` per leggere da stdin | [9. CLI, MCP e cron](IDEADX.md#9-cli-mcp-e-cron) |
| Argomenti posizionali | `todoapp todos update 1 Milk` | [9. CLI, MCP e cron](IDEADX.md#9-cli-mcp-e-cron) |
| `.Confirm` con segnaposti | `{id}` con i nomi dei campi come stanno sul filo, e `String()` se c'è | [7. Gruppi](IDEADX.md#7-gruppi) |
| MCP su stdio | `todoapp mcp` | [9. CLI, MCP e cron](IDEADX.md#9-cli-mcp-e-cron) |
| Hint MCP | `mcp.ReadOnly`, `mcp.Destructive` | [9. CLI, MCP e cron](IDEADX.md#9-cli-mcp-e-cron) |
| Risultato MCP | `Body` come `structuredContent` e come testo. Uno stream non può essere un tool | [9. CLI, MCP e cron](IDEADX.md#9-cli-mcp-e-cron) |
| Cookie su MCP | Uno per sessione, mai visti dal modello. Un server stateless con cookie blocca l'avvio | [9. CLI, MCP e cron](IDEADX.md#9-cli-mcp-e-cron) |
| Cron con più orari | Un comando con input obbligatorio blocca l'avvio | [9. CLI, MCP e cron](IDEADX.md#9-cli-mcp-e-cron) |

### Estensioni e lifecycle

| Concetto | Cosa è | Dove |
| --- | --- | --- |
| Tabella del lifecycle | Dichiarazione, Build, Init, Serve, Shutdown, con cosa succede se una fase fallisce | [10. Estensioni](IDEADX.md#10-scrivere-unestensione) |
| Ordine dello shutdown | Stop del lavoro nuovo, attesa delle chiamate, cancellazione degli `Start`, chiusura degli `Init` al contrario | [10. Estensioni](IDEADX.md#10-scrivere-unestensione) |
| `ShutdownTimeout` | Quanto aspettare le chiamate in corso | [10. Estensioni](IDEADX.md#10-scrivere-unestensione) |
| `app.Init` / `app.Shutdown` | Per le fasi 3 e 5 nei test | [10. Estensioni](IDEADX.md#10-scrivere-unestensione) |
| `gowuwu.Group`, `gowuwu.Command`, `gowuwu.Call` | I tipi che vede un'estensione | [10. Estensioni](IDEADX.md#10-scrivere-unestensione), [11. Metodi delle estensioni](IDEADX.md#11-aggiungere-metodi-alla-catena-e-al-comando) |
| `cmd.Wrap`, `cmd.Errors` | Regola ed errori aggiunti a un comando da `Each` | [10. Estensioni](IDEADX.md#10-scrivere-unestensione), [11. Metodi delle estensioni](IDEADX.md#11-aggiungere-metodi-alla-catena-e-al-comando) |
| `c.With(ctx)` | Passa un nuovo context, per esempio quello del tracer | [10. Estensioni](IDEADX.md#10-scrivere-unestensione) |
| `c.Meta` | Legge un header come `Authorization` | [11. Metodi delle estensioni](IDEADX.md#11-aggiungere-metodi-alla-catena-e-al-comando) |
| `SetCommand` | Un'impostazione che vale solo su un comando. Vince quella più vicina | [11. Metodi delle estensioni](IDEADX.md#11-aggiungere-metodi-alla-catena-e-al-comando) |
| Conflitto tra metodi | Se due pacchetti aggiungono lo stesso metodo, si sceglie scrivendolo su `App` | [11. Metodi delle estensioni](IDEADX.md#11-aggiungere-metodi-alla-catena-e-al-comando) |
| `NewResource` e `Release` | Una risorsa per chiamata, chiusa con l'errore del comando (transazioni) | [11. Metodi delle estensioni](IDEADX.md#11-aggiungere-metodi-alla-catena-e-al-comando) |
| Funzioni di package per `auth` | `auth.MustUser(ctx)` per i pacchetti che non conoscono `App` | [11. Metodi delle estensioni](IDEADX.md#11-aggiungere-metodi-alla-catena-e-al-comando) |
| Goroutine | L'utente va letto prima di avviarle | [11. Metodi delle estensioni](IDEADX.md#11-aggiungere-metodi-alla-catena-e-al-comando) |

### Canali custom e test

| Concetto | Cosa è | Dove |
| --- | --- | --- |
| `cmd.Expose` / `cmd.Exposed` | Collega il comando a un indirizzo del canale | [12. Canale custom](IDEADX.md#12-scrivere-un-canale) |
| `gowuwu.Request{Channel, Read, Hook}` e `ReadJSON` | La richiesta che un canale passa a `cmd.Run` | [12. Canale custom](IDEADX.md#12-scrivere-un-canale) |
| Interfaccia del canale | Il canale definisce la sua interfaccia (`Reader`) e la cerca con una type assertion | [12. Canale custom](IDEADX.md#12-scrivere-un-canale) |
| `cmd.Fields`, `cmd.Out`, `NewSchemas` | Per documentare un canale | [12. Canale custom](IDEADX.md#12-scrivere-un-canale) |
| `gowuwu.Test` | Esegue solo la funzione, senza regole né validazione | [13. Test](IDEADX.md#13-test) |
| `webtest.NewResponse`, `webtest.Check` | Testa un metodo `HTTP()` e controlla che le risposte siano descritte in OpenAPI | [13. Test](IDEADX.md#13-test) |
| Nomi controllati in CI | Si confrontano `app.Spec()` e `app.Commands()` con una copia salvata | [13. Test](IDEADX.md#13-test) |

## Solo `IDEADX-orlando.md`

### Comandi

| Concetto | Cosa è | Dove |
| --- | --- | --- |
| Interfacce di comandi | `TodoCommands` elenca i comandi. Il nome finisce in `Commands` | [1. Comandi](IDEADX-orlando.md#1-i-comandi) |
| `Bind[I](impl)` | Dice quale valore implementa l'interfaccia. Se manca un metodo, non compila | [1. Comandi](IDEADX-orlando.md#1-i-comandi) |
| Ogni metodo va aggiunto | Un comando dell'interfaccia non aggiunto blocca l'avvio | [1. Comandi](IDEADX-orlando.md#1-i-comandi) |
| Decorator | Un'implementazione che cambia un solo comando, come una cache | [1. Comandi](IDEADX-orlando.md#1-i-comandi) |
| OpenAPI senza implementazione | Il documento si genera senza DB | [1. Comandi](IDEADX-orlando.md#1-i-comandi), [7. Prototipo](IDEADX-orlando.md#7-cosa-è-stato-provato) |
| Limiti delle interfacce | Quelle generiche si rifiutano. Una incorporata dà comandi diversi. Una sola implementazione per app | [8. Da decidere](IDEADX-orlando.md#8-da-decidere-o-provare) |
| Nome dalla funzione Go | Il comando si riconosce dal nome che Go dà alla funzione, un formato non garantito | [8. Da decidere](IDEADX-orlando.md#8-da-decidere-o-provare) |
| Organizzazione dei file | Tutto quello che riguarda una cosa in un file. Si divide per comando, mai per tipo | [1. Comandi](IDEADX-orlando.md#1-i-comandi) |

### Errori

| Concetto | Cosa è | Dove |
| --- | --- | --- |
| Codice e messaggio | Ogni errore ha un codice per i client e un messaggio per le persone | [2. Errori](IDEADX-orlando.md#2-errori) |
| `NewError(status, code, message)` | La forma generale, di cui gli shortcut sono casi | [2. Errori](IDEADX-orlando.md#2-errori) |
| Enum dei codici | Per ogni comando e status, `code` è un enum. In TypeScript diventa una union | [2. Errori](IDEADX-orlando.md#2-errori) |
| `oneOf` | Schema per uno status con errori con e senza dati | [2. Errori](IDEADX-orlando.md#2-errori) |
| Obiettivi degli errori | Appartengono al comando, nessun codice solo per elencarli, chi registra non li conosce | [2. Errori](IDEADX-orlando.md#2-errori) |
| Sintassi alternativa | `Err`…`Err8` e `NoErrors` nella firma, con alias per le firme lunghe | [2. Errori](IDEADX-orlando.md#2-errori) |
| Errori come tipi | `struct{ gowuwu.NotFound[TodoNotFound] }`. Codice e messaggio vengono dal nome | [2. Errori](IDEADX-orlando.md#2-errori) |
| `Fail[T]` | Errore con uno status qualsiasi, con i tag `status`, `message`, `code` | [2. Errori](IDEADX-orlando.md#2-errori) |
| Errori con header | Un campo `header`, come `Retry-After` | [2. Errori](IDEADX-orlando.md#2-errori) |
| Controlli a compile time | `error` nella firma, un tipo che non è un errore, implementazione con errori diversi | [2. Errori](IDEADX-orlando.md#2-errori) |
| Bug del compilatore | Nel codice generico che converte `Err[T]` in `error` | [7. Prototipo](IDEADX-orlando.md#7-cosa-è-stato-provato) |

### Output e metodi per canale

| Concetto | Cosa è | Dove |
| --- | --- | --- |
| Campi senza tag = body | Anche per embedding, come `Todo` in `Created` | [3. Output](IDEADX-orlando.md#3-output) |
| `body:"*"` | Il campo è tutto il body: lista, numero o byte | [3. Output](IDEADX-orlando.md#3-output) |
| 204 implicito | Un output senza campi senza tag non ha body | [3. Output](IDEADX-orlando.md#3-output) |
| Blocchi all'avvio dell'output | Cookie senza tag, `body:"*"` insieme ad altri campi, nomi duplicati, JSON proprio | [3. Output](IDEADX-orlando.md#3-output) |
| `Status` doppio | Con un tipo incorporato che ha anche lui `Status` | [3. Output](IDEADX-orlando.md#3-output) |
| Un canale riceve solo il body | Status, header e cookie solo se li chiede | [3. Output](IDEADX-orlando.md#3-output) |
| Conferma nel metodo `CLI()` | `a.Confirm(...)`, fatta dopo la validazione. Serve un input dedicato | [4. Metodo per canale](IDEADX-orlando.md#4-un-metodo-per-canale) |
| `MCP(*mcp.Request)` | Metodo per la conferma su MCP | [4. Metodo per canale](IDEADX-orlando.md#4-un-metodo-per-canale), [8. Da decidere](IDEADX-orlando.md#8-da-decidere-o-provare) |
| Sicurezza fuori dai metodi per canale | I controlli non stanno solo nel metodo del canale, firma del webhook compresa | [4. Metodo per canale](IDEADX-orlando.md#4-un-metodo-per-canale) |

### App ed estensioni

| Concetto | Cosa è | Dove |
| --- | --- | --- |
| `Branch` | Un'altra `App` sotto questa, con gli stessi metodi | [5. Una sola App](IDEADX-orlando.md#5-una-sola-app) |
| `gowuwu.Core[App]` e `gowuwu.App` pronta | Il tipo da incorporare, e un'app con solo il core | [5. Una sola App](IDEADX-orlando.md#5-una-sola-app) |
| `a.Wrap` diretto | `Wrap(regola, errori...)`, con gli errori che vanno in OpenAPI | [6. Estensioni](IDEADX-orlando.md#6-estensioni) |
| `.Use` su un comando | Un'estensione su un solo comando | [6. Estensioni](IDEADX-orlando.md#6-estensioni) |
| Estensione con opzioni | Una funzione che restituisce l'estensione, come `Monitor(db)` | [6. Estensioni](IDEADX-orlando.md#6-estensioni) |
| `Ready` | Un controllo finale prima dell'avvio | [6. Estensioni](IDEADX-orlando.md#6-estensioni) |
| `Main` | Gestisce gli argomenti del programma | [6. Estensioni](IDEADX-orlando.md#6-estensioni) |
| Dipendenze tra estensioni | Un'estensione dichiara una sua `App` con quello che le serve, come `health` | [6. Estensioni](IDEADX-orlando.md#6-estensioni) |
| Dipendenze facoltative | Un'estensione non può aggiungere una rotta solo se c'è HTTP | [8. Da decidere](IDEADX-orlando.md#8-da-decidere-o-provare) |
| Estensioni con comandi | `auth` aggiunge `SessionCommands`, e i canali li sceglie chi la usa | [6. Estensioni](IDEADX-orlando.md#6-estensioni) |

### Input delle regole

| Concetto | Cosa è | Dove |
| --- | --- | --- |
| Regole con input | Una regola riceve `Ctx[In]`, con gli stessi tag, `InTransform` e validazione dei comandi | [6. Estensioni](IDEADX-orlando.md#6-estensioni) |
| `header` e `cookie` solo dal canale | Non si possono falsificare dal body, dai parametri MCP o da un messaggio | [6. Estensioni](IDEADX-orlando.md#6-estensioni) |
| Stesso campo, stesso valore | Regola e comando con lo stesso campo partono dallo stesso valore | [6. Estensioni](IDEADX-orlando.md#6-estensioni) |
| 401 prima di 400 | Ogni regola legge il suo input quando tocca a lei | [6. Estensioni](IDEADX-orlando.md#6-estensioni) |
| `WithInput` | Passa l'input di una regola a `Call` | [6. Estensioni](IDEADX-orlando.md#6-estensioni) |
| `securityScheme` | `Authorization` diventa uno schema di sicurezza in OpenAPI | [6. Estensioni](IDEADX-orlando.md#6-estensioni) |
| Campo del path solo per la regola | Come `OrgID` in `member` | [6. Estensioni](IDEADX-orlando.md#6-estensioni) |
| Header di risposta dalle regole | Non ancora possibile, da decidere | [8. Da decidere](IDEADX-orlando.md#8-da-decidere-o-provare) |
| `MustUser` senza `.SignedIn()` | Il comando fallisce, e il framework non lo vede all'avvio | [6. Estensioni](IDEADX-orlando.md#6-estensioni) |
| Token nella cronologia | `--authorization` resta nella cronologia del terminale | [6. Estensioni](IDEADX-orlando.md#6-estensioni) |

### Canali

| Concetto | Cosa è | Dove |
| --- | --- | --- |
| `Link` / `Links` | Collega il comando al canale e restituisce i comandi collegati | [6. Estensioni](IDEADX-orlando.md#6-estensioni) |
| `l.JSON`, `l.Run` | Prepara una richiesta JSON ed esegue il comando | [6. Estensioni](IDEADX-orlando.md#6-estensioni) |
| `Request{Prepare, Confirm, Details, Header, Cookie}` | Le funzioni facoltative di una richiesta | [6. Estensioni](IDEADX-orlando.md#6-estensioni) |
| `Here`, `At`, `Endpoint` | Funzioni avanzate per `web.Handle` | [6. Estensioni](IDEADX-orlando.md#6-estensioni) |
| Identità dal canale | Una chat mette l'utente nel `context`, e l'app lo collega ad `auth` con una regola | [6. Estensioni](IDEADX-orlando.md#6-estensioni) |
| `Location` ricavato | Il path di `Location` ricavato dal comando `Get` | [8. Da decidere](IDEADX-orlando.md#8-da-decidere-o-provare) |

### Prototipo

| Concetto | Cosa è | Dove |
| --- | --- | --- |
| Prototipo | `prototypes/orlando/`, con cosa è stato provato e cosa no | [7. Prototipo](IDEADX-orlando.md#7-cosa-è-stato-provato) |
| Test con flag | `-race`, `-trimpath`, `-ldflags=-s`, senza ottimizzazioni, su Go 1.27.4 | [7. Prototipo](IDEADX-orlando.md#7-cosa-è-stato-provato) |
| TypeScript provato | `openapi-typescript` 7.4.4 e TypeScript 5.6.3 | [7. Prototipo](IDEADX-orlando.md#7-cosa-è-stato-provato) |
