# Reminder

Punti aperti su `IDEADX.md`. Quando ne decidiamo uno, si aggiorna `IDEADX.md` e si toglie la voce da qui

## 1. `null` su un campo `*T`

`UpdateTodo` ha `Title *string` (riga 114 e riga 528), e il file non dice cosa succede con `"title": null`. Oggi `*T` tratta null come assente, quindi un client che manda `null` per svuotare un campo riceve 200 e il valore resta quello di prima.

Proposta: null su un `*T` è un 422 sul campo (`code: "null"`). `*T` è facoltativo e non accetta null, `opt.Nullable[T]` è facoltativo e accetta null. Sulla CLI, `--null` su un `*T` dà lo stesso errore. Va scritto nella sezione 5.

## 2. `Doc.Errors` scritto a mano

Riga 134: gli errori di un'op si elencano a mano. Va contro "ogni informazione si scrive una volta": se qualcuno aggiunge un `return ErrNotFound` in un comando e non aggiorna `Doc.Errors`, `--help`, lo schema MCP e l'OpenAPI sono sbagliati.

Le strade in discussione:

- un generatore con analisi statica (`go/packages` + `go/types`) che parte da ogni comando, segue le chiamate e raccoglie i `problem.New` e gli enum (`type Status string` con le sue `const`). Scrive un file, e `Doc.Errors` resta per spiegazioni e per i casi che l'analisi non vede (interfacce, errori costruiti a runtime);
- la stessa analisi usata come controllo in `go vet`, senza file generati: `Doc.Errors` resta a mano, ma se manca un errore lo segnalano l'editor o la CI.

## 3. Regole del tag `header`

La tabella della sezione 5 ha `header`, ma non dice:

- quali tipi converte: `string`, `int`, `bool` di sicuro; `time.Time` in che formato; i tipi con `encoding.TextUnmarshaler`; gli header ripetuti o separati da virgole come `[]string`;
- con che nome compare su MCP. Sulla CLI il kebab-case dell'header (`--x-request-id`) va bene, ma `"X-Request-Id"` come chiave JSON è scomodo: meglio il nome del campo Go?
- se si possono leggere `Authorization`, `Cookie`, `Content-Type`. Leggerli dal comando scavalca i plugin: per `Authorization` e `Cookie` sarebbe meglio un errore di boot;
- che il binder legge gli header standard (`If-Match`, `Range`, `Date`) come testo, senza la loro sintassi RFC.

## 4. La conferma non vale una volta sola

Sezione 12, riga 336: "il server non salva niente". Senza uno store degli stati già usati, la stessa conferma firmata si può ripetere finché non scade. Su un'op `effect.Destructive` un agente, o chi ha intercettato la chiamata, può rifarla senza che la persona confermi di nuovo.

Da decidere: è un limite accettato (va scritto, con una scadenza breve), oppure si aggiunge uno store facoltativo in `channel.MCPConfig` per chi gira su più repliche.

## 5. Ordine dei plugin dei moduli

Riga 245: "`s.Modules(a, b, c)` è l'ordine di Start, dei loro plugin e della richiesta". Non dice se i plugin che un modulo installa in `Setup` girano prima o dopo quelli scritti con `s.Use` nel main.

Il piano della sezione 14 dà già un indizio: `security` e `observability` hanno `main.go:40` e `main.go:41`, cioè la riga di `s.Modules`. Se `Setup` gira dentro `s.Modules`, i plugin dei moduli sono `s.Use` scritti su quella riga, e vale la regola della riga 220 ("l'ordine è quello scritto"). Basta scriverlo.

Nello stesso piano `security` sta prima di `observability`, quindi il tracing non vede i 429 del rate limit né i rifiuti del CORS. O si scambiano i due moduli nell'esempio, o il tracing va sempre per primo.

## 6. I plugin globali dei moduli non si tolgono

Un modulo installa i suoi plugin su tutta l'app (riga 237), e un plugin non si toglie da un'op. Un'op che non vuole il rate limit di `security`, come un webhook con tanto traffico, non ha via d'uscita: neanche un gruppo senza quel plugin basta. Per il CSRF non è un problema, perché le richieste che non vengono da un browser passano. Per il rate limit sì.

La riga 246 ha già la regola giusta: "I plugin per alcune op soltanto sono campi del modulo" (come `Need` di `authz`). Il rate limit è proprio uno di questi, quindi `security` dovrebbe darlo come campo e non installarlo da solo. In alternativa il limite si configura per path nella config del modulo.

Stessa cosa nell'esempio `cachectl`: `Headers` è un campo esportato, ma `Setup` lo installa comunque su tutta l'app. Chi lo usa anche su un gruppo lo fa girare due volte.
