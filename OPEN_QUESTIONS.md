# Open Questions

Punti ancora aperti sul design, che è `IDEADX-improved.md`. I riferimenti a righe e sezioni sono a quel file. Quando ne decidiamo uno, si aggiorna `IDEADX-improved.md` e si toglie la voce da qui.

## Lifecycle

Il lifecycle va specificato come API pubblica. Chi usa il framework quasi non lo vede, ma chi scrive un'estensione o un canale dipende da quando gira ogni fase e in che ordine. Nel documento bastano due tabelle, una per l'app e una per la chiamata, con ordine, garanzie e cosa succede se una fase fallisce. L'implementazione non va descritta.

La base è la tabella di `IDEADX.md`, sezione 10: dichiarazione, Build, Init, Serve e Shutdown, più l'ordine dello shutdown.

### Lifecycle dell'app

1. **Quando gira `Setup`/`Extend`?** Alla creazione dell'app, prima degli `Add` dell'utente? In quel caso può leggere solo la configurazione, mentre gli `Each`, che girano a Build, vedono tutti i comandi.
2. **Dove sta `Ready`** (proposta di Orlando)? È la fine di Build, dopo tutti gli `Each`? Va messo nella tabella. In ogni caso i canali devono calcolare binding (path, query) e OpenAPI **dopo** tutti gli `Each`, perché `cmd.Wrap` può aggiungere a un comando una regola con il suo input. Nel prototipo `web` lo fa prima, e i campi da path e query della regola non funzionano.
3. **`Init` gira per ogni comando della CLI?** Anche per `--help` o per un comando che non usa il DB? Proposta: per `--help` no.
4. **`todoapp mcp` su stdio** è un comando della CLI o una fase Serve? Da questo dipende se partono gli `Start` e il cron.
5. **`Call` dopo Build ma prima di `Init`:** è permesso? Se il comando usa una risorsa aperta da `Init`, nei test fallisce in modo poco chiaro.
6. **Shutdown con lavoro aperto:** cosa succede a uno stream SSE, a un job del cron in corso e a una sessione MCP? Un secondo SIGTERM forza l'uscita?
7. **«Pronta»:** il momento in cui l'app è pronta (tutti gli `Init` finiti, tutti i canali in ascolto) si espone, per esempio a un health check?
8. **Nei test:** `app.Init` e `app.Shutdown` a mano, oppure chiusura automatica con `t.Cleanup`?
9. **Metodi della radice chiamati su un ramo.** In Go un ramo (`Branch()`) ha lo stesso tipo della radice, quindi `Run`, `Handler`, `Spec`, `Init`, `Shutdown` e `Config` compilano anche su un ramo, ma lì non hanno senso. Cosa succede? Proposta: un errore a `Build`, come «Run va chiamato sulla radice». In alternativa, questi metodi potrebbero stare fuori dal tipo, per esempio `gowuwu.Run(app)`.

### Lifecycle di una chiamata

Ora è sparso in più sezioni. Va scritto come una sola lista ordinata, valida per ogni canale e per `Call`:

1. regole, ognuna con il suo input se si adottano gli input delle regole;
2. binding dell'input del comando;
3. metodo del canale (`HTTP()`, `CLI()`…);
4. `InTransform`;
5. tag `validate`;
6. `Validate`;
7. conferma;
8. comando;
9. `Release` delle risorse (`NewResource`);
10. scrittura dell'output.

Da decidere:

- **`Release` gira prima di scrivere la risposta?** Deve girare prima: se il commit fallisce, il client deve ricevere un errore, non un 201.
- **Testo della conferma:** usa i valori di prima o di dopo `InTransform`? Nel prototipo di Orlando usa quelli di prima.
- **Errori in ogni passo:** per ogni passo va scritto quale errore arriva al client. Per esempio, una regola che blocca prima del binding dà 401 anche con un JSON sbagliato.
