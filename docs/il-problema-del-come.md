# Il problema del "come"

Questo file riassume una ricerca sul design e le domande ancora aperte. **Qui non c'è niente di deciso.** Serve a ragionare insieme.

## Il problema

> gowuwu prende i comandi, che poi si collegano al "come" entra l'input ed esce l'output.

Un comando dice **cosa** succede. Un canale, come REST o la CLI, dice **come** leggere l'input e mostrare l'output.

A volte però il "come" dipende sia dal comando sia dal canale: un cookie dopo il login, 200 o 201, un valore letto da un header, un redirect. Vorremmo rispettare tutte queste regole:

- il comando non conosce i canali, e la sua logica è la stessa per tutti;
- chi registra un comando non ne conosce i dettagli;
- c'è un solo modo per fare una cosa, nei casi semplici e in quelli particolari;
- i canali della community hanno le stesse possibilità di quelli ufficiali;
- OpenAPI conosce le possibilità importanti prima di eseguire un comando;
- niente magia e poco codice.

Per questo anche i tag come `header:"..."` sull'input sono nel posto sbagliato: descrivono il "come".

**Non abbiamo trovato una soluzione che rispetti tutte queste regole.** La ricerca ha confrontato quattro idee, e i due revisori finali hanno concluso entrambi: "nessuna di queste".

## Esiste già qualcosa del genere?

Alcuni pezzi sì. Tra i circa 50 sistemi guardati non ne abbiamo trovato uno che rispetti tutte le regole. Questo non dimostra che non esista.

- **Pikku** (TypeScript): il comando cambia la sessione senza conoscere i cookie. [Un middleware HTTP](https://github.com/pikkujs/pikku/blob/251606ee/packages/core/src/middleware/auth-cookie.ts) scrive il cookie quando la sessione cambia. Secondo la ricerca, il cookie non compare nella documentazione generata, e non risulta un controllo generale che il canale possa consegnare la sessione.
- **Kubernetes** (Go): [`Update`](https://github.com/kubernetes/kubernetes/blob/v1.34.0/staging/src/k8s.io/apiserver/pkg/registry/rest/rest.go#L264) restituisce anche un `bool` che dice se l'oggetto è stato creato. [HTTP lo trasforma in 200 o 201](https://github.com/kubernetes/kubernetes/blob/v1.34.0/staging/src/k8s.io/apiserver/pkg/endpoints/handlers/update.go#L247), e [la documentazione li contiene entrambi](https://github.com/kubernetes/kubernetes/blob/v1.34.0/staging/src/k8s.io/apiserver/pkg/endpoints/installer.go#L876). Non collega però lo stesso comando a tanti canali.
- **[xyz-go](https://github.com/ejfkdev/xyz-go/blob/456f792d/README.md)** (Go): collega lo stesso comando a REST, CLI e MCP con una catena molto simile alla nostra. Secondo la ricerca, i dettagli stanno nella definizione, nei tag o nell'output HTTP. [Il suo OpenAPI](https://github.com/ejfkdev/xyz-go/blob/456f792d/httpapi/openapi.go#L110) elenca solo il 200 tra i successi, più gli errori 400, 404 e 500.

Le parti principali delle idee esistono già. Non abbiamo trovato la combinazione di tutte, ma questo non basta per chiamarla innovativa.

## Perché giriamo in tondo

> Se due comandi danno al canale le stesse informazioni, una regola generale non può sapere che uno vuole 200 e l'altro 201.

Nemmeno un valore `true` basta: per un comando può voler dire "creata", per un altro "non letta". Questa differenza deve stare da qualche parte:

| Dove la scriviamo | Cosa succede |
| --- | --- |
| In chi registra | Deve conoscere i dettagli del comando |
| Nel comando, come dettaglio del canale | Il comando conosce il canale |
| Nel canale, per quel comando | Il canale conosce il comando |
| In un pezzo separato | Se serve solo nei casi speciali, sono due modi. Se serve sempre, c'è più codice |
| Come significato nel comando o nei suoi tipi | Può essere giusto, oppure solo un tag con un altro nome |
| Da nessuna parte | Quel dettaglio non si può avere |

La generazione può trovare un'informazione scritta nel codice, ma non può inventarla.

Questo **non** dimostra che il framework sia impossibile. Vuol dire che non può supportare qualsiasi dettaglio, per qualsiasi comando e canale, rispettando tutte le regole. Inoltre, un canale che non sa tenere privato un segreto creato dal server deve rifiutare i login che devono consegnarlo.

## Le quattro idee provate

| Idea | Perché non basta |
| --- | --- |
| **Il significato sta nei tipi** | Copre più casi, ma può essere un tag nascosto. In una prova, insegnare a REST un nuovo tipo ha cambiato la risposta da 200 a 400 |
| **Il comando chiede che succeda qualcosa** | Iniziare una sessione è un'azione vera. "Ho creato" invece era solo un metadato con un altro nome. Inoltre, all'avvio non si può sapere cosa chiederà una normale funzione |
| **Solo dati, con meno funzioni** | È semplice, ma perde 201, cookie automatici e altri dettagli HTTP. La prova con un valore speciale per il login poteva mandare il cookie anche se il login veniva rifiutato |
| **Il risultato contiene un codice creato per la chiamata** | Per 200 o 201 serve salvarlo, per esempio in una colonna del database. In una prova, due pagamenti fatti dal codice senza quel codice sono diventati uno solo |

Sono piccole prove, non un framework completo.

## Una domanda utile

> Se i canali non esistessero e chiamassimo `Login` solo dal codice, cosa dovrebbe restituire: solo `User`, o anche una nuova sessione?

- **Anche la sessione:** fa parte del risultato. Resta da capire come consegnarla in modo sicuro, ma non per forza serve un sistema per tutti i dettagli.
- **Solo `User`:** dall'output, il canale non può sapere che deve creare un cookie. L'informazione deve arrivare da un'altra parte, oppure si rinuncia al login automatico con cookie.

Login e 200/201 potrebbero essere due problemi diversi. Non è detto che serva una sola soluzione per entrambi.

## Dobbiamo fare un passo indietro?

Una possibilità è partire solo da HTTP ed eventualmente aggiungere la CLI. **Avere meno canali però non basta: conta se condividono la stessa funzione.**

| Strada | Cosa succede al problema | Cosa perdiamo o dobbiamo risolvere |
| --- | --- | --- |
| **Solo HTTP** | Il controller conosce HTTP, quindi può scegliere status, header e cookie: **il conflitto tra comando e canale sparisce**. Resta da capire come documentare gli status e gli errori possibili | Non usiamo la stessa funzione su più canali. Dobbiamo capire in cosa siamo migliori di Fuego |
| **HTTP e CLI con la stessa funzione** | **Il conflitto resta**, ma i canali sono due e li conosciamo | Servono regole chiare per entrambi e bisogna decidere quali dettagli non supportare |
| **HTTP e CLI con funzioni separate** | Ognuna conosce il proprio canale, quindi il conflitto sparisce. La logica comune sta in normali funzioni Go | Bisogna scrivere una funzione per ogni canale |
| **Qualsiasi canale** | Il conflitto resta, anche per i canali che non conosciamo | Bisogna accettare limiti chiari |

## Da discutere

- [ ] Usare la stessa funzione su più canali è il motivo principale per fare gowuwu, o è un extra?
- [ ] Se partiamo solo da HTTP, cosa rende la DX nettamente migliore di Fuego?
- [ ] La CLI deve usare la stessa funzione di HTTP o può averne una sua?
- [ ] Se teniamo più canali, a quali dettagli siamo disposti a rinunciare?
- [ ] Cosa dovrebbe restituire `Login`, se esistesse solo Go?
