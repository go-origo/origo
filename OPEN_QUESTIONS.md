# Open Questions

Punti ancora aperti su `IDEADX.md`. Quando ne decidiamo uno, si aggiorna `IDEADX.md` e si toglie la voce da qui.

## 1. `Doc.Errors` scritto a mano

Sezione 6: gli errori di un'op si elencano a mano. Va contro "ogni informazione si scrive una volta": se qualcuno aggiunge un `return ErrNotFound` in un comando e non aggiorna `Doc.Errors`, `--help`, lo schema MCP e l'OpenAPI sono sbagliati. Stesso discorso per gli enum (`type Status string` ripetuti in `oneof=open done`).

Le strade in discussione:

- un generatore con analisi statica (`go/packages` + `go/types`) che parte da ogni comando, segue le chiamate e raccoglie i `problem.New` e gli enum (`type Status string` con le sue `const`). Scrive un file, e `Doc.Errors` resta per spiegazioni e per i casi che l'analisi non vede (interfacce, errori costruiti a runtime);
- la stessa analisi usata come controllo in `go vet`, senza file generati: `Doc.Errors` resta a mano, ma se manca un errore lo segnalano l'editor o la CI.

## 2. Regole del tag `header`

La tabella della sezione 5 ha `header`, ma non dice:

- quali tipi converte: `string`, `int`, `bool` di sicuro; `time.Time` in che formato; i tipi con `encoding.TextUnmarshaler`; gli header ripetuti o separati da virgole come `[]string`;
- con che nome compare su MCP. Sulla CLI il kebab-case dell'header (`--x-request-id`) va bene, ma `"X-Request-Id"` come chiave JSON è scomodo: meglio il nome del campo Go?
- se si possono leggere `Authorization`, `Cookie`, `Content-Type`. Leggerli dal comando scavalca i plugin: per `Authorization` e `Cookie` sarebbe meglio un errore di boot;
- che il binder legge gli header standard (`If-Match`, `Range`, `Date`) come testo, senza la loro sintassi RFC.

## 3. Plugin che dipendono da parametri di input (multi-tenant da path)

Sezione 9: i plugin girano tutti prima del binding dell'input (così senza token esce 401 e non 422). Funziona quando il tenant sta nel token (`User.Org`), ma non quando un utente appartiene a più org e il tenant arriva da un parametro come `GET /orgs/{orgId}/todos`.

Oggi un plugin che volesse caricare `Org` da `orgId` dovrebbe leggere `c.Request().PathValue("orgId")`, che è HTTP-only e rompe CLI e MCP.

Da decidere:
- aggiungere una fase di pre-bind solo per i campi `path` (o un helper `c.Param("orgId")` cross-canale) disponibile ai plugin dopo l'auth;
- oppure lasciare il caricamento del tenant-da-path a un helper dentro il comando, tenendo i plugin solo per ciò che deriva dalla sessione/trasporto.

## 4. Comandi di un modulo usati senza registrare il modulo

Sezione 10: un plugin creato da un modulo (come `access.Need` o `cache.Headers`) può essere tracciato dal framework per fallire al boot se il modulo non sta in `s.Modules(...)`. Ma un metodo di un modulo come `cl.Purge` passato a `app.Handle` è solo un `method value` Go: a runtime `reflect` non vede il receiver `*cleanup.Module`, quindi dimenticare `cl` in `s.Modules(...)` non viene intercettato.

Da decidere: accettare che i costruttori dei moduli validino subito (o restituiscano `(*Module, error)`), oppure introdurre un modo esplicito per legare un comando al suo modulo.
