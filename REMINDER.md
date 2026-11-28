# Reminder

Punti in cui `IDEADX.md` descrive ancora lo stato vecchio. Sono aperti: quando li decidiamo, si aggiorna `IDEADX.md` e si toglie la voce da qui. La discussione sta nei commenti su Notion (Proposta DX, sezione "Da decidere").

## 1. If-Match

Oggi è un `int` con `validate:"required"`, quindi se manca è 422 (righe 293 e 1549). La RFC 9110 vuole un entity-tag tra virgolette (`If-Match: "3"`), e un client che rimanda l'`ETag` ricevuto prenderebbe un 422 su una richiesta corretta.

Proposta: un tipo `app.IfMatch[int]`. Il binder toglie le virgolette e il comando riceve sempre un numero. Header mancante: 428 (RFC 6585). Tag debole `W/"3"`: rifiutato. Versione diversa: 412, come oggi. Sulla CLI resta `--if-match 3`. In uscita l'output dichiara la versione (per esempio `ETag() string`) e HTTP scrive l'header `ETag`.

## 2. `"title": null` con `*string`

Il file non dice cosa succede. Oggi `*string` tratta null come assente, quindi un client che manda `null` per svuotare un campo riceve 200 e il valore resta quello di prima.

Proposta: null su un `*T` è un 422 sul campo (`code: "null"`). `*T` è facoltativo ma non accetta null, `opt.Nullable[T]` è facoltativo e accetta anche null. Va nella tabella di "Input" e in "Lo stesso input su ogni canale" (`--null` su un `*T` dà lo stesso errore).

## 3. `Doc.Errors` scritto a mano

Riga 396: gli errori di un'op si elencano a mano in `Doc.Errors`. Questo va contro "ogni informazione si scrive una volta". Se qualcuno aggiunge un `return ErrLocked` nello store e non aggiorna `Doc.Errors`, l'OpenAPI è sbagliata.

In discussione con Orlando ci sono due strade:

- un generatore con analisi statica (`go/packages` + `go/types`) che segue le chiamate da ogni comando, raccoglie i `problem.New` e gli enum (`type Status string` con le sue `const`) e scrive un file. `Doc.Errors` resta per spiegazioni e per i casi che l'analisi non vede (interfacce, errori costruiti a runtime);
- la stessa analisi usata come controllo in `go vet`, senza generare file: `Doc.Errors` resta a mano, ma un errore mancante lo segnalano l'editor o la CI.

## 4. i18n e `.Detail`

Il modulo i18n traduce `detail` (riga 911), ma il file non dice come. Per tradurlo, `.Detail(format, args...)` deve tenere separati formato e argomenti fino alla risposta, perché la stringa di formato è la chiave del catalogo. Va scritto anche che i `title` tradotti si preparano all'avvio, uno per ogni lingua del catalogo, e che i log restano in lingua originale.
