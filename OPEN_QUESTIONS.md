# Open Questions

Punti ancora aperti sul design, che è `IDEADX-improved.md`. I riferimenti a righe e sezioni sono a quel file. Quando ne decidiamo uno, si aggiorna `IDEADX-improved.md` e si toglie la voce da qui.

## 1. Errori elencati a mano con `.Errors`

Sezione 4: gli errori dei comandi si elencano a mano con `.Errors(ErrNotFound)`, su un comando o su un gruppo. Quelli dell'input e delle estensioni si documentano da soli, ma quelli che il comando restituisce no. Se qualcuno aggiunge un `return Todo{}, ErrX` e non aggiorna `.Errors`, OpenAPI e la descrizione per CLI e MCP sono sbagliati. Va contro "un errore si dichiara una volta". Lo stesso vale per gli enum: un `type Status string` con le sue `const` si ripete nei tag `oneof=open done`.

Le strade in discussione:

- un generatore con analisi statica (`go/packages` + `go/types`) che parte da ogni comando, segue le chiamate e raccoglie i `gowuwu.NewError` e gli enum. Scrive un file, e `.Errors` resta per i casi che l'analisi non vede (interfacce, errori costruiti a runtime);
- la stessa analisi usata come controllo in `go vet`, senza file generati: `.Errors` resta a mano, ma se manca un errore lo segnalano l'editor o la CI.

## 2. Regole del tag `header` e di `c.Meta`

Sezione 2: basta un tag per leggere un header, come ``Key string `header:"Idempotency-Key"` ``. Sezione 10: `c.Meta` legge un header su HTTP e MCP e `--meta` sulla CLI. Il file non dice:

- con che nome un campo `header` compare sulla CLI e su MCP: il nome dell'header (`--idempotency-key`, `"Idempotency-Key"`) o quello del campo Go (`key`)?
- da dove arriva su MCP: dagli header della richiesta HTTP, che un client MCP di solito non controlla per singola chiamata, o dagli argomenti del tool?
- se si possono leggere `Authorization`, `Cookie` e `Content-Type`. Leggerli da un input scavalca le estensioni: per `Authorization` e `Cookie` sarebbe meglio un errore di avvio;
- che gli header standard (`If-Match`, `Range`, `Date`) si leggono come testo, senza la loro sintassi RFC;

## 3. Lifecycle delle estensioni

Il lifecycle c'è, ma è implicito e diviso in tre pezzi: `Extend` gira in `NewApp` (riga 273), i callback di `Each` girano al build (righe 207 e 213), e `Start` gira con l'app e si ferma quando il suo context finisce (riga 210). Mancano lo stop, l'ordine di avvio e di spegnimento, la readiness e il drain.

Andrebbe un attimo definito bene.

### Proposta

Cinque fasi esplicite e due aggiunte all'API: `Init` e il rilascio in `Provide`.

| Fase | Quando | Cosa gira | Se fallisce |
| --- | --- | --- | --- |
| 1. Dichiarazione | `NewApp`, `Use`, `Extend` | le estensioni aggiungono comandi, gruppi e impostazioni | |
| 2. Build | `Build()` / `Run()` | `Each`, dall'esterno all'interno. Poi l'albero è congelato: un `Each` che aggiunge comandi è un errore di avvio | tutti gli errori insieme, nessuna porta aperta |
| 3. Init | sempre, anche per un comando CLI | gli `Init`, nell'ordine dei `Use` | si fermano al contrario quelli già partiti, e si esce |
| 4. Serve | solo con `todoapp` senza argomenti | i canali si aprono, poi partono gli `Start` | uno muore e si spegne tutto, come un errgroup |
| 5. Shutdown | SIGTERM, o la fine del comando CLI | i quattro passi sotto | |

Lo shutdown va in quest'ordine:

1. Tutti i canali smettono di prendere lavoro nuovo: HTTP non accetta connessioni, il cron non pianifica, il topic si disiscrive.
2. Si aspettano le chiamate in corso, fino a `app.ShutdownTimeout(30 * time.Second)`.
3. Si cancellano i ctx degli `Start`.
4. Gli stop degli `Init` girano al contrario, quindi DB e tracer si chiudono per ultimi.

```go
func observability(g *gowuwu.Group) {
	var tp *trace.TracerProvider
	g.Init(func(ctx context.Context) (stop func(context.Context) error, err error) {
		tp, err = newTracerProvider(ctx)
		return tp.Shutdown, err
	})
	g.Each(func(cmd *gowuwu.Command) error {
		cmd.Wrap(func(c *gowuwu.Call, next gowuwu.Next) error {
			ctx, span := tp.Tracer("gowuwu").Start(c, cmd.Name)
			defer span.End()
			return next(c.With(ctx))
		})
		return nil
	})
}

app.Provide(func(c *gowuwu.Call) (Tx, gowuwu.Release, error) {
	tx, err := db.Begin(c)
	return tx, func(cmdErr error) error {
		if cmdErr != nil {
			return tx.Rollback()
		}
		return tx.Commit()
	}, err
})
```

- `Init` serve per le risorse: si apre sempre e si chiude sempre. `Start` serve per i loop di lunga durata e gira solo in modalità serve.
- Un canale passa a `cmd.Run` un ctx suo, che il passo 2 aspetta prima di cancellarlo. Il ctx di `Start` serve solo a smettere di ricevere.
- L'app è pronta quando tutti gli `Init` sono finiti e tutti i canali sono in ascolto.
- Nei test, `Build()` si ferma alla fase 2. Per le fasi 3 e 5 servono `app.Init(ctx)` e `app.Shutdown(ctx)`.

## 4. Auth, permessi e conferma umana

Il design non copre:

- **l'utente corrente**: non c'è un esempio di sessione né una regola su come un'estensione lo dà su HTTP, CLI e MCP;
- **i permessi** (`authz`: ruoli, `Need`, regole sulle righe) e il comportamento di MCP, che nascondeva i tool che il chiamante non può usare;
- **la conferma umana** per le op distruttive su CLI e MCP;
- **gli effetti** (`read`, `write`, `destructive`), quindi MCP non ha più gli hint read-only o destructive dei tool.

In più `/mcp` sta sullo stesso HTTP senza autenticazione. Va deciso se queste cose tornano come estensioni ufficiali, e con che API, prima di considerare il design chiuso.

## 5. Binding implicito: sì, ma con override opzionale

Il binding per nome (path se c'è il `{parametro}`, query per GET e DELETE, body per gli altri) va bene come default. Ogni scelta implicita però deve avere un override opzionale, senza cambiare il resto dell'input:

- **la sorgente**: c'è già con i tag `path`, `query`, `header`, `cookie` e `body`;
- **il nome sul filo**: `json` cambia il nome nel body, ma va chiarito se vale anche per query, flag CLI e proprietà MCP, oppure se serve un tag per canale;
- **il nome pubblico del comando**: `.Name` c'è già, ma rinominare un metodo o un campo cambia l'API pubblica senza che nessuno se ne accorga. Un override scritto (`.Name("todos.cleanup")`, `json:"dueAt"`) blocca il nome. Va deciso se in CI basta il confronto con `app.Spec()` o se il framework deve avvisare quando un nome pubblico deriva solo dal nome Go.

---

Le voci 1-5 citano righe e sezioni di `IDEADX-improved.md` al commit `bf641a6`, e alcune API sono cambiate da allora. Le voci sotto si riferiscono alla versione attuale. Il codice provato è in [`prototype/`](prototype/README.md). Dove c'è una proposta, non è ancora decisa.

## 6. Come fa un comando a scegliere lo status HTTP

Sezione 8: `.Status(201)` si scrive fuori dal comando, che quindi non può scegliere lo status in base al risultato. Servono tre cose insieme:

- il comando può scegliere il risultato;
- OpenAPI conosce in anticipo tutti gli status possibili;
- il core e il comando non conoscono HTTP.

Proposta: come `gowuwu.NotFound` diventa 404, anche i risultati hanno un significato valido per ogni canale. Il tipo di output dice quali sono possibili, e `web` li trasforma in status. Per esempio `gowuwu.Created[Todo]` diventa 201, mentre `gowuwu.Saved[Todo]` può diventare 200 o 201. Gli altri canali usano solo la `Todo`. I nomi sono da decidere. Una piccola prova fuori dal prototipo funziona, ma non è ancora nel prototipo. Vanno definiti anche redirect, file, header e cookie.

## 7. Perché MCP e tRPC si montano e HTTP no

Sezioni 8 e 9: `web` apre la porta e gestisce le rotte, mentre `mcp` e `trpc` si montano dentro `web` con `app.Mount`. Così `web` ha un ruolo diverso dagli altri canali.

Proposta, non ancora provata: un piccolo pacchetto esterno al core gestisce solo il server HTTP, cioè porta, middleware e path. `web`, `mcp`, `trpc` e i canali della community lo usano tutti allo stesso modo, e il server si crea una volta sola. Nel main non servono più `Mount`: il path è nella config del canale, come `mcp.Config{Path: "/mcp"}`. Un canale apre il suo path solo se almeno un comando è collegato.

## 8. Canali solo sul comando o anche sul gruppo

Oggi `.CLI()`, `.MCP()` e gli altri si scrivono su ogni comando, come `.Get(...)`. Su un gruppo si scriverebbe meno, ma si potrebbero esporre anche comandi aggiunti lì da un modulo. Orientamento attuale: solo sul comando, senza scorciatoie speciali per i canali ufficiali.

## 9. `unsafe` in `app.Call`

`app.Call(ctx, todos.Create, in)` deve sapere a quale istanza di `Todos` appartiene il metodo. Go non offre un modo documentato, quindi il prototipo usa `unsafe` in un solo file. Se il layout interno di Go cambia, le chiamate ai metodi danno errore. Va provato a ogni nuova versione di Go. L'alternativa senza `unsafe` è tenere in una variabile ogni comando da chiamare.

## 10. Utente di un comando chiamato da un handler

Con `app.Call(r.Context(), ...)`, il comando usa lo stesso utente e gli stessi altri dati della richiesta, come la lingua. Un altro utente si imposta con `auth.WithUser`. Va confermato che sia il default giusto.
