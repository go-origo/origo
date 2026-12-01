# Concetti

Ogni concetto di `IDEADX.md`, con un riassunto e il link alla sezione in cui compare. Quelli ancora da decidere sono in fondo.

## Comandi

| Concetto | Cosa è | Dove |
| --- | --- | --- |
| Forma del comando | `func(c *Ctx[In]) (Out, gowuwu.Err[...])`, un metodo di un'interfaccia. Senza errori suoi: `gowuwu.NoErrors`. `c` è anche un `context.Context` | [Intro](IDEADX.md#gowuwu), [1. Esempio](IDEADX.md#1-un-esempio-completo) |
| Interfacce `...Commands` | `TodoCommands` elenca i comandi. Con un tipo che non è un'interfaccia `...Commands`, l'app non parte | [Aggiungere un comando](IDEADX.md#aggiungere-un-comando) |
| `New` restituisce l'interfaccia | Se manca un metodo o una firma è sbagliata, non compila | [Aggiungere un comando](IDEADX.md#aggiungere-un-comando) |
| Dipendenze nei campi | Le dipendenze sono i campi della struct che implementa l'interfaccia, come `Service{db}` | [1. Esempio](IDEADX.md#1-un-esempio-completo) |
| `Add` | Registra un comando senza esporlo: `a.Add(todo.Create)` | [Aggiungere un comando](IDEADX.md#aggiungere-un-comando) |
| Nome pubblico | Dall'interfaccia senza `Commands` e dal metodo: `todo.create`. Si cambia con `.Name("...")` | [Aggiungere un comando](IDEADX.md#aggiungere-un-comando) |
| Limiti delle interfacce | Firma scritta due volte, interfacce generiche rifiutate, quelle incorporate danno comandi diversi, nome ricavato da un formato di Go non garantito | [Aggiungere un comando](IDEADX.md#aggiungere-un-comando) |
| `Call` | Esegue un comando dal codice, con regole e validazione. È tipizzato, trova il comando dall'interfaccia e restituisce l'errore originale | [Chiamare un comando](IDEADX.md#chiamare-un-comando) |
| Un comando non chiama un altro comando | Il codice in comune va in una normale funzione Go | [Chiamare un comando](IDEADX.md#chiamare-un-comando) |
| `Command` | Ritrova un comando già aggiunto, anche da un'estensione, per collegarlo ai canali. Se manca, l'app non parte | [Collegare un comando](IDEADX.md#collegare-un-comando-aggiunto-da-unestensione) |
| `CheckAll` | Un test che fallisce se un metodo di un'interfaccia non è stato aggiunto. Serve una riga per interfaccia | [Comandi dimenticati](IDEADX.md#trovare-i-comandi-dimenticati) |
| Cambiare implementazione | Un'implementazione finta nei test, o una che cambia un solo comando, come una cache. Due valori della stessa interfaccia in due rami, con `.Name` | [Cambiare implementazione](IDEADX.md#cambiare-implementazione) |
| Organizzazione dei file | Consiglio: un package per dominio e un file per comando, mai un file per tipo | [Organizzare i file](IDEADX.md#organizzare-i-file) |
| `App` e `Ctx` in `app/app.go` | Un package a parte, così gli import non diventano ciclici | [1. Esempio](IDEADX.md#1-un-esempio-completo), [Organizzare i file](IDEADX.md#organizzare-i-file) |
| `NoInput` | Comando o regola senza input | [6. Regole](IDEADX.md#6-regole), [Aggiungere metodi](IDEADX.md#aggiungere-metodi) |

## Input

| Concetto | Cosa è | Dove |
| --- | --- | --- |
| Binding HTTP | Un tag `http` decide la sorgente. Senza tag: path se il nome è un `{parametro}`, altrimenti query con GET e DELETE, body con POST, PUT e PATCH | [Da dove arriva l'input](IDEADX.md#da-dove-arriva-linput) |
| Input su CLI, MCP e cron | Opzioni o argomenti sulla CLI, parametri del tool su MCP. Cron non passa input: un campo obbligatorio blocca l'avvio | [Da dove arriva l'input](IDEADX.md#da-dove-arriva-linput) |
| Tag con il nome del canale | `http:"..."`, `cli:"..."`, `mcp:"..."`. `validate` e `result` non hanno prefisso. Ogni canale legge solo il suo | [I tag](IDEADX.md#i-tag) |
| Valori dei tag | `http`: `path`, `query`, `header`, `cookie`, `body`, `status`. `cli`: `flag`. `mcp`: `header`. Un tag contiene una cosa sola | [I tag](IDEADX.md#i-tag) |
| Tag controllati all'avvio | `http:"qurey=..."` o un `header:"..."` senza canale bloccano l'avvio, anche per canali che l'app non usa | [I tag](IDEADX.md#i-tag) |
| Nome del canale sbagliato | `htpp:"..."` sembra il tag di un'altra libreria: in un input il campo diventa un normale valore | [I tag](IDEADX.md#i-tag) |
| `InTransform`, `validate`, `Validate` | Prepara i dati, poi i tag di `go-playground/validator`, poi i controlli su più campi. L'errore elenca i campi sbagliati | [Preparare e controllare l'input](IDEADX.md#preparare-e-controllare-linput) |

## Output

| Concetto | Cosa è | Dove |
| --- | --- | --- |
| Output senza tag | Tutto l'output è il risultato | [L'output](IDEADX.md#loutput) |
| `result:"*"` | Indica il risultato quando ci sono anche status, header o cookie. Va su un solo campo, anche incorporato | [L'output](IDEADX.md#loutput) |
| Tutti o nessuno | O nessun campo ha un tag `http` o `result`, o ce l'hanno tutti. Altrimenti l'app non parte | [L'output](IDEADX.md#loutput) |
| `http:"status=200,201"` | Gli status possibili. Zero vuol dire il primo. Uno status fuori dal tag dà sempre 500 | [L'output](IDEADX.md#loutput) |
| Header, `default` e cookie | `http:"header=..."`, `default:"text/csv"`, `http.Cookie` con `header=Set-Cookie` | [L'output](IDEADX.md#loutput) |
| 204 | Un output senza risultato non ha body | [L'output](IDEADX.md#loutput) |
| Blocchi all'avvio dell'output | Cookie senza tag, tag dentro il tipo con `result:"*"`, un tipo con JSON proprio incorporato | [L'output](IDEADX.md#loutput) |
| Un canale riceve solo il risultato | Status, header e cookie solo se li chiede, come HTTP | [L'output](IDEADX.md#loutput) |
| `Created` + `Location` | Il 201 con l'indirizzo della todo | [1. Esempio](IDEADX.md#1-un-esempio-completo) |
| `gowuwu.Stream[T]` | Più risultati. HTTP usa SSE se il client lo chiede | [WebSocket](IDEADX.md#websocket) |

## Metodi per canale e ordine di una chiamata

| Concetto | Cosa è | Dove |
| --- | --- | --- |
| Metodi per canale | `HTTP`, `CLI` e `MCP` sull'input e sull'output, per i casi che i tag non coprono | [Un metodo per canale](IDEADX.md#un-metodo-per-canale) |
| Tre regole dei metodi | I tag dichiarano e il metodo riempie. Il metodo aggiunge, non sostituisce. Il metodo sull'input prepara solo i dati | [Un metodo per canale](IDEADX.md#un-metodo-per-canale) |
| Sicurezza fuori dai metodi | La firma di un webhook va in una regola o nel comando, altrimenti `Call` e gli altri canali la saltano | [Un metodo per canale](IDEADX.md#un-metodo-per-canale) |
| Conferma | `a.Confirm(...)` nel metodo `CLI()`, `r.Confirm(...)` in `MCP()`. Si fa solo con un input valido. `--yes` la salta | [Un metodo per canale](IDEADX.md#un-metodo-per-canale) |
| Ordine di una chiamata | Regole, input, metodo del canale, `InTransform`, `validate`, `Validate`, conferma, comando, `Release`, output | [L'ordine di una chiamata](IDEADX.md#lordine-di-una-chiamata) |
| `Release` | Chiude le risorse prima di scrivere l'output: se il commit fallisce, il client riceve un errore | [L'ordine di una chiamata](IDEADX.md#lordine-di-una-chiamata) |

## Errori

| Concetto | Cosa è | Dove |
| --- | --- | --- |
| Errori nella firma | L'unico modo: `Err`…`Err8` o `NoErrors` nella firma del comando. Errori diversi tra interfaccia e implementazione non compilano | [4. Errori](IDEADX.md#4-errori) |
| Errore come tipo | `struct{ gowuwu.NotFound[TodoNotFound] }`: status dallo shortcut, codice e messaggio dal nome. `code` e `message` li cambiano | [4. Errori](IDEADX.md#4-errori) |
| Shortcut e `Fail` | `Invalid`, `Unauthenticated`, `Forbidden`, `NotFound`, `Conflict`, `Limited`, `Unavailable`, `Timeout`. Per gli altri status `gowuwu.Fail` con `status:"402"`. Accanto a uno shortcut, `status` blocca l'avvio | [4. Errori](IDEADX.md#4-errori) |
| Status nel core | Non riguarda solo HTTP: la CLI lo traduce in un exit code, MCP in un errore del tool | [4. Errori](IDEADX.md#4-errori) |
| Errore con dei dati | Un tipo con dei campi. I campi `http:"header=..."` diventano header, come `Retry-After`, gli altri vanno nella risposta | [4. Errori](IDEADX.md#4-errori) |
| Problem JSON | Su HTTP un errore è `application/problem+json` | [4. Errori](IDEADX.md#4-errori) |
| Errori non dichiarati | Il client riceve un 500 generico, il log dice cosa è successo | [4. Errori](IDEADX.md#4-errori) |
| `errors.Is` e `errors.AsType` | Chi chiama riconosce l'errore anche avvolto con `%w` | [4. Errori](IDEADX.md#4-errori) |
| Errori delle regole | Una regola non ha firma: i suoi errori si scrivono dopo di lei, `a.Wrap(member, NotAMember{})` | [4. Errori](IDEADX.md#4-errori), [6. Regole](IDEADX.md#6-regole) |
| Enum dei codici | In OpenAPI ogni comando e status ha un enum, che in TypeScript diventa una union. Con e senza dati: `oneOf` | [4. Errori](IDEADX.md#4-errori) |

## App e rami

| Concetto | Cosa è | Dove |
| --- | --- | --- |
| Tipo `App` dell'utente | Una struct con `gowuwu.Core[App]` e solo i canali e le estensioni che servono | [1. Esempio](IDEADX.md#1-un-esempio-completo), [5. App e rami](IDEADX.md#5-app-e-rami) |
| `gowuwu.App` | Un'app pronta con il solo core, senza canali | [5. App e rami](IDEADX.md#5-app-e-rami) |
| `Ctx` dell'app | `type Ctx[In any] = gowuwu.AppCtx[App, In]`, con `c.Ext()` per i metodi delle estensioni | [1. Esempio](IDEADX.md#1-un-esempio-completo) |
| `NewApp` con le configurazioni | `gowuwu.NewApp[app.App](web.Config{...}, auth.Config{...})`. Una configurazione che nessuno usa blocca l'avvio | [5. App e rami](IDEADX.md#5-app-e-rami) |
| `Branch` | Un ramo della stessa app. Quello che metti in un punto vale lì e sotto, mai sopra o accanto | [5. App e rami](IDEADX.md#5-app-e-rami) |
| `.Path` | Prefisso dei path di un ramo | [1. Esempio](IDEADX.md#1-un-esempio-completo), [5. App e rami](IDEADX.md#5-app-e-rami) |
| Metodi della radice su un ramo | `Run`, `Exec`, `Handler` e `Spec` su un ramo danno errore | [5. App e rami](IDEADX.md#5-app-e-rami) |

## Regole

| Concetto | Cosa è | Dove |
| --- | --- | --- |
| Regola (`Wrap` + `Next`) | Codice intorno ai comandi, su ogni canale e con `Call`. Su app, ramo o comando. Gli errori dopo la regola vanno in OpenAPI | [6. Regole](IDEADX.md#6-regole) |
| `c.Channel()` e `c.CommandName()` | Il canale della chiamata (`gowuwu.HTTP`, `CLI`, `MCP`, `Cron`) e il nome del comando | [6. Regole](IDEADX.md#6-regole) |
| Regole con input | Stessi tag, `InTransform`, validazione e metodi per canale dei comandi. L'input va da solo in OpenAPI, CLI e MCP | [Input delle regole](IDEADX.md#le-regole-hanno-un-input-come-i-comandi) |
| Campo del path solo per la regola | Come `OrgID` in `member`: il comando non ne ha bisogno | [Input delle regole](IDEADX.md#le-regole-hanno-un-input-come-i-comandi) |
| `securityScheme` | `Authorization` diventa uno schema di sicurezza in OpenAPI | [Input delle regole](IDEADX.md#le-regole-hanno-un-input-come-i-comandi) |
| Campi protetti | In una regola, un campo con `header`, `cookie` o `flag` arriva solo dal canale, mai dal body, dai parametri MCP o da un messaggio | [Campi protetti](IDEADX.md#header-cookie-e-opzioni-sono-protetti) |
| `WithInput` | Passa l'input di una regola a `Call`, per esempio il token di un messaggio | [Campi protetti](IDEADX.md#header-cookie-e-opzioni-sono-protetti), [Code e bot](IDEADX.md#code-e-bot) |
| Stesso campo, stesso valore | Regola e comando con lo stesso campo non protetto partono dallo stesso valore | [Campi protetti](IDEADX.md#header-cookie-e-opzioni-sono-protetti) |
| 401 prima di 400 | Una regola gira prima che si legga l'input del comando | [Campi protetti](IDEADX.md#header-cookie-e-opzioni-sono-protetti) |
| Token nella cronologia | `--authorization` resta nella cronologia del terminale | [Campi protetti](IDEADX.md#header-cookie-e-opzioni-sono-protetti) |
| `Each` + `cmd.Wrap` | Sceglie i comandi prima dell'avvio e aggiunge la stessa regola di `a.Wrap`. In OpenAPI è solo sui comandi scelti | [Scegliere i comandi](IDEADX.md#scegliere-i-comandi-prima-dellavvio) |
| `cmd.Exposed` | Dice se un comando è su un canale. Sceglie il comando, non la chiamata, e non dipende dall'ordine delle estensioni | [Scegliere i comandi](IDEADX.md#scegliere-i-comandi-prima-dellavvio) |

## Estensioni

| Concetto | Cosa è | Dove |
| --- | --- | --- |
| Estensione come funzione | Riceve l'app o un ramo e può fare tutto quello che fa l'utente, tranne creare canali. Si aggiunge con `Use` | [7. Estensioni](IDEADX.md#7-estensioni) |
| Estensione con opzioni | Una funzione che restituisce l'estensione, come `Monitor(db)` | [7. Estensioni](IDEADX.md#7-estensioni) |
| `.Use` su un comando | Un'estensione su un solo comando | [7. Estensioni](IDEADX.md#7-estensioni) |
| Metodi di un'estensione | `Add`, `Command`, `Branch`, `Use`, `Wrap`, `Each`, `Ready`, `Init`, `Start`, `Main`, `Config`, `Fail`, `Set`, `Find` | [7. Estensioni](IDEADX.md#7-estensioni) |
| Dividere la propria app | Una funzione come `addTodos(todo)`, aggiunta con `Use` | [7. Estensioni](IDEADX.md#7-estensioni) |
| `Needs` | Un'estensione dichiara quello che le serve, come `health` con HTTP. Se manca nell'`App`, l'app non parte | [Dipendenze](IDEADX.md#quando-unestensione-ha-bisogno-di-unaltra) |
| `Ext[S]` | Aggiunge metodi alla catena, come `.SignedIn()`, e a `c.Ext()`, come `MustUser()` | [Aggiungere metodi](IDEADX.md#aggiungere-metodi) |
| `Setup` | Un'estensione in `App` parte da sola | [Aggiungere metodi](IDEADX.md#aggiungere-metodi) |
| `NewValue` | Un valore per chiamata, come l'utente impostato da `.SignedIn()` | [Aggiungere metodi](IDEADX.md#aggiungere-metodi) |
| `auth` di esempio | `.SignedIn()`, `MustUser()`, `WithUser`, e i comandi `SessionCommands`. Non importa nessun canale | [Aggiungere metodi](IDEADX.md#aggiungere-metodi) |
| Estensioni con comandi | L'estensione aggiunge comandi, chi la usa sceglie i canali con `Command` | [Aggiungere metodi](IDEADX.md#aggiungere-metodi) |
| `MustUser` senza `.SignedIn()` | Il comando fallisce, e il framework non lo vede all'avvio: serve un test | [Aggiungere metodi](IDEADX.md#aggiungere-metodi) |
| Ordine di avvio | `Setup`, `Each`, nomi, percorsi e OpenAPI, `Ready`, `Init` (non con l'aiuto della CLI), `Main` o `Start`, chiusura al contrario | [L'ordine di avvio](IDEADX.md#lordine-di-avvio) |
| OpenAPI senza DB | `Build`, `Handler` e `Spec` non fanno girare `Init` e `Start` | [L'ordine di avvio](IDEADX.md#lordine-di-avvio) |

## Canali

| Concetto | Cosa è | Dove |
| --- | --- | --- |
| Canali fissi | HTTP, CLI, MCP e cron. Solo gowuwu può aggiungerne, grazie a `internal/channel` | [8. Canali](IDEADX.md#8-canali) |
| Canali nell'`App` | `web.Routes`, `cli.CommandLine`, `mcp.Tools`, `cron.Jobs` | [8. Canali](IDEADX.md#8-canali) |
| Canali su un comando | `.Get`/`.Post`/`.Put`/`.Patch`/`.Delete`, `.CLI()`, `.MCP(mcp.ReadOnly)`, `.Cron("@every 1h")` | [8. Canali](IDEADX.md#8-canali) |
| MCP | Via stdio con `todoapp mcp`, o su HTTP con `Mount` | [8. Canali](IDEADX.md#8-canali) |
| `Handle`, `Mount`, `Middleware` | Un handler `net/http` protetto dalle regole, l'handler di un altro canale, dei middleware `net/http` | [HTTP](IDEADX.md#http) |
| `Handler` e `Spec` | Un `http.Handler` senza aprire porte, e OpenAPI | [HTTP](IDEADX.md#http) |
| WebSocket | Non è un canale: `Handle` con una libreria. Con il login via cookie va controllato l'`Origin` | [WebSocket](IDEADX.md#websocket) |
| Code e bot | Non sono canali: `Start` e `Call`, con `WithInput` o `WithUser` | [Code e bot](IDEADX.md#code-e-bot) |

## Prototipo

| Concetto | Cosa è | Dove |
| --- | --- | --- |
| Prototipo | `prototypes/v0.2/`, con `go test ./...` da `gowuwu/`, da `example/` e da `playground/` | [9. Il prototipo](IDEADX.md#9-il-prototipo) |
| Cosa funziona | Comandi, tag, errori nella firma, regole, `Exposed`, estensioni, avvio, HTTP, CLI, MCP via HTTP, cron, coda, WebSocket, OpenAPI e TypeScript | [9. Il prototipo](IDEADX.md#9-il-prototipo) |
| Cosa non è provato | Stream, MCP via stdio, cron con orari in cinque parti, WebSocket con cookie o HTTP/2, `oneOf` in TypeScript | [9. Il prototipo](IDEADX.md#9-il-prototipo) |
| Go 1.27.4 | I test passano anche con `-race`, `-trimpath`, `-ldflags=-s` e senza ottimizzazioni | [9. Il prototipo](IDEADX.md#9-il-prototipo) |

## Da decidere

| Concetto | Cosa è | Dove |
| --- | --- | --- |
| Possibile bug di Go con `Err` | Nel codice generico che converte `Err` in `error`. Si riproduce in `prototypes/v0.2/checks/go-error-bug` | [10.1](IDEADX.md#1-il-possibile-bug-di-go-con-err) |
| `Init`, `Start` e `Config` su un ramo | Compilano e valgono per tutta l'app. Bloccarli romperebbe le estensioni | [10.2](IDEADX.md#2-cosa-fanno-init-start-e-config-su-un-ramo) |
| Nome del tipo `gowuwu.Command` | Il tipo che riceve `Each` va rinominato | [10.3](IDEADX.md#3-come-chiamiamo-il-tipo-gowuwucommand) |
| Header di risposta dalle regole | Proposta: la regola ha un output, e vince sul comando | [10.4](IDEADX.md#4-come-può-una-regola-aggiungere-header-alla-risposta) |
| Lifecycle | MCP via stdio, `Call` prima di `Init`, spegnimento con lavoro aperto, app pronta, risorse nei test, testo della conferma | [10.5](IDEADX.md#5-cosa-manca-al-lifecycle) |
| Cosa manca al prototipo | Metodi sull'output, `HTTP()` e `MCP()` sull'input, `Validate`, `Release`, exit code della CLI | [10.6](IDEADX.md#6-cosa-manca-al-prototipo) |
| gRPC | Un modulo separato, con `api.proto` generato dalle struct e salvato nel repo. Si aggiunge solo se resta semplice | [10.7](IDEADX.md#7-aggiungiamo-grpc) |
