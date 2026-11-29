# Bank: esempio di HTTP tipato

Una banca piccola, scritta per vedere come si usa gowuwu se lo status e gli header della risposta diventano campi dell'output. Il codice non compila: il framework con questa API ancora non c'è, e il package `store` (il database) è fuori dall'esempio di proposito.

Parte da `IDEADX-improved.md` e aggiunge due idee discusse dopo: l'HTTP tipato e gli errori dichiarati sui tipi (`docs/errors-from-types.md`).

## File

| File | Cosa contiene |
| --- | --- |
| `main.go` | la registrazione: path, canali, auth, conferme, timeout |
| `app/app.go` | `App` con le estensioni e `Ctx` |
| `session/session.go` | estensione di sessione: legge il cookie, aggiunge `.SignedIn()`, `.Role()` e `c.Ext().Customer()` |
| `domain/domain.go` | tipi del dominio (`ID`, `IBAN`, `Cents`) con i loro errori |
| `auth/auth.go` | login con cookie, logout, profilo |
| `accounts/accounts.go` | conti: lista, apertura, dettaglio con ETag, movimenti paginati, estratto CSV, stream, chiusura |
| `transfers/transfers.go` | bonifici con Idempotency-Key e tre status di successo |
| `consents/consents.go` | callback open banking con redirect 303 |
| `admin/admin.go` | blocco conto e approvazione bonifici, solo per il ruolo admin |

## Le regole che l'esempio segue

La registrazione contiene solo scelte di chi monta: path, canali, `.SignedIn()`, `.Role("admin")`, `.Confirm(...)`, `.Timeout(...)`. In `main.go` non c'è nessun `.Status` e nessun `.Errors`.

Tutto il resto lo dice il comando con i suoi tipi:

| Nel codice | Effetto |
| --- | --- |
| output come tipo normale (`[]domain.Account`) | è il body, status 200 |
| `Status int` con il tag `status:"201,200,202"` | status dinamico, solo tra quelli elencati. Se resta 0 vale il primo |
| campo con `header:"Location"` nell'output | header della risposta |
| `http.Cookie` con `header:"Set-Cookie"` | cookie. `MaxAge: -1` lo cancella |
| `Body []byte` più l'header `Content-Type` | body grezzo, qui un CSV |
| `gowuwu.NoOutput` | 204 |
| `gowuwu.Stream[T]` | righe JSON oppure SSE |
| `cookie:"session"` o `header:"Idempotency-Key"` nell'input | la sorgente del campo. Gli altri campi seguono il binding implicito |
| metodo `Errors()` su un tipo dell'input | errori in OpenAPI per ogni comando che usa quel tipo. L'output non si guarda |
| errore-struct con `Unwrap()` verso un errore del framework | i campi vanno nel body, lo status lo dà l'errore restituito da `Unwrap` |
| `MarshalText`/`UnmarshalText` su un tipo (`Cents`) | stessa forma su HTTP, CLI e MCP: `"25.50"` |

Un esempio di errore che segue il tipo: `NewTransfer.From` è un `domain.ID`, e `domain.ID` dichiara `ErrAccountNotFound`. Il 404 compare da solo su `POST /transfers`, e nessuno lo scrive alla registrazione.

## HTTP

```console
$ curl -i -X POST localhost:8080/login -d '{"email":"ada@bank.example","password":"correct horse"}'
HTTP/1.1 200 OK
Set-Cookie: session=7f3c9a...; Path=/; Max-Age=86400; HttpOnly; Secure; SameSite=Lax
Content-Type: application/json

{"id":"cus_1","name":"Ada","email":"ada@bank.example"}

$ curl -i -b session=7f3c9a... -X POST localhost:8080/accounts -d '{"name":"Risparmi","currency":"EUR"}'
HTTP/1.1 201 Created
Location: /accounts/acc_2
Content-Type: application/json

{"id":"acc_2","iban":"IT60X0542811101000000123456","name":"Risparmi","balance":"0.00","currency":"EUR","frozen":false}

$ curl -i -b session=7f3c9a... -X POST localhost:8080/transfers \
    -H 'Idempotency-Key: 5b8e1c7e-0f7a-4c55-9a0e-2d8f6f1d3b11' \
    -d '{"from":"acc_1","to":"DE89 3704 0044 0532 0130 00","amount":"25","note":"affitto"}'
HTTP/1.1 201 Created
Location: /transfers/tr_81

{"id":"tr_81","from":"acc_1","to":"DE89370400440532013000","amount":"25.00","note":"affitto","state":"done","at":"2026-11-29T21:40:00Z"}
```

`Idempotency-Key` è facoltativa. Con la chiave, rimandare la stessa richiesta dà `200 OK` con lo stesso body e il bonifico non parte due volte. Senza chiave ogni richiesta è un bonifico nuovo. Sopra i 10.000 euro la risposta è `202 Accepted` con `"state":"pending_approval"`.

```console
$ curl -i -b session=7f3c9a... -X POST localhost:8080/transfers \
    -d '{"from":"acc_1","to":"DE89370400440532013000","amount":"150"}'
HTTP/1.1 422 Unprocessable Entity
Content-Type: application/problem+json

{"type":"about:blank","title":"insufficient funds","status":422,"available":"120.00","missing":"30.00"}

$ curl -i -b session=7f3c9a... 'localhost:8080/accounts/acc_1/statement?month=2026-10'
HTTP/1.1 200 OK
Content-Type: text/csv
Content-Disposition: attachment; filename="acc_1-2026-10.csv"

date,payee,note,amount
2026-10-01,Landlord,affitto,-850.00
2026-10-27,ACME Srl,stipendio,2400.00

$ curl -i 'localhost:8080/consents/callback?code=xyz&state=abc'
HTTP/1.1 303 See Other
Location: https://bank.example/accounts/linked/con_9

$ curl -i -b session=7f3c9a... -X DELETE localhost:8080/accounts/acc_1
HTTP/1.1 409 Conflict
Content-Type: application/problem+json

{"type":"about:blank","title":"move the balance out before closing the account","status":409}
```

## CLI

La CLI stampa solo il body. Il cookie del login finisce in `~/.config/bank/cookies.json` (permessi 0600) e i comandi dopo lo leggono da lì.

```console
$ bank auth login --email ada@bank.example --password 'correct horse'
id     cus_1
name   Ada
email  ada@bank.example

$ bank accounts list
id     iban                         name      balance  currency  frozen
-----  ---------------------------  --------  -------  --------  ------
acc_1  IT02A0301503200000003517230  Conto     120.00   EUR       false
acc_2  IT60X0542811101000000123456  Risparmi  0.00     EUR       false

$ bank transfers send --from acc_1 --to 'DE89 3704 0044 0532 0130 00' --amount 25 --note affitto
Send 25.00 to DE89370400440532013000? [y/N] y
id      tr_81
from    acc_1
to      DE89370400440532013000
amount  25.00
state   done

$ bank transfers send --from acc_1 --to DE89370400440532013000 --amount 150 --yes
error: insufficient funds (available 120.00, missing 30.00)
$ echo $?
1

$ bank accounts statement acc_1 --month 2026-10 > ottobre.csv
$ bank accounts watch acc_1
2026-11-29T21:41:03Z  -25.00  DE89370400440532013000  affitto
^C

$ bank auth logout
$ bank accounts list
error: sign in first
```

Lo status 201, 200 o 202 non si vede e l'exit code è 0. `Location` ed `ETag` compaiono solo con `--headers`.

## MCP

```text
auth.login        auth.logout       auth.me (read only)
accounts.list     accounts.open     accounts.get (read only)
accounts.history  accounts.close (destructive, chiede conferma)
transfers.send    (chiede conferma)
```

Restano fuori `accounts.statement` e `accounts.watch`, collegati solo a HTTP e CLI. Fuori anche la callback, che è solo HTTP, e i comandi admin.

Su MCP il login tiene il cookie sul server, uno per sessione MCP. Il modello riceve questo:

```json
{
  "structuredContent": {"id": "cus_1", "name": "Ada", "email": "ada@bank.example"},
  "_meta": {"session": "started"}
}
```

Il token non arriva mai al modello. Con il server MCP in modalità stateless `auth.login` non si avvia, perché non c'è un posto dove tenere il cookie: l'app si ferma al build con un errore.

## OpenAPI di `POST /transfers`

Tutto viene dalla firma di `Send` e dai tipi che usa.

```yaml
/transfers:
  post:
    operationId: transfers.send
    parameters:
      - {name: Idempotency-Key, in: header, required: false, schema: {type: string, format: uuid}}
      - {name: session, in: cookie, required: true, schema: {type: string}}
    requestBody:
      content:
        application/json:
          schema:
            type: object
            additionalProperties: false
            required: [from, to, amount]
            properties:
              from: {type: string}
              to: {type: string}
              amount: {type: string, pattern: '^-?\d+(\.\d{0,2})?$', example: "25.50"}
              note: {type: string, maxLength: 140}
    responses:
      "200": {description: OK, headers: {Location: {schema: {type: string}}}, content: {application/json: {schema: {$ref: "#/components/schemas/Transfer"}}}}
      "201": {description: Created, headers: {Location: {schema: {type: string}}}, content: {application/json: {schema: {$ref: "#/components/schemas/Transfer"}}}}
      "202": {description: Accepted, headers: {Location: {schema: {type: string}}}, content: {application/json: {schema: {$ref: "#/components/schemas/Transfer"}}}}
      "400": {description: "invalid input; not a valid IBAN; an amount looks like 25 or 25.50; cannot send money to the same account"}
      "401": {description: sign in first}
      "404": {description: "account not found; no account with this IBAN"}
      "422":
        description: insufficient funds
        content:
          application/problem+json:
            schema:
              allOf:
                - $ref: "#/components/schemas/Problem"
                - {type: object, required: [available, missing], properties: {available: {type: string}, missing: {type: string}}}
      "423": {description: the account is frozen}
      "500": {description: internal error}
```

Da dove arriva ogni riga:

| Risposta | Fonte |
| --- | --- |
| 200, 201, 202 con `Location` | `Sent.Status` con il suo tag, e `Sent.Location` |
| 400 | validazione, `IBAN.Errors()`, `Cents.Errors()`, `NewTransfer.Errors()` |
| 401 | estensione di sessione, per via di `.SignedIn()` |
| 404 | `domain.ID` (campo `From`) e `domain.IBAN` (campo `To`) |
| 422 con lo schema | i campi di `InsufficientFunds`, lo status di `ErrInsufficientFunds` |
| 423 | `ErrFrozen` con `web.Status(423)` |

## Decisioni prese scrivendo l'esempio

1. **Gli errori si cercano nell'input e nel `Ctx`, mai nell'output.** Altrimenti `accounts.list` mostrerebbe il 404 di `domain.ID` solo perché restituisce dei conti. Il prototipo `prototypes/errtypes` è stato corretto e ha un test che lo controlla.
2. **Lo status di un errore si scrive in un modo solo**, sull'errore del framework (`gowuwu.Invalid(...)`, `.With(web.Status(422))`). Un errore-struct come `InsufficientFunds` porta i dati e restituisce quell'errore da `Unwrap()`, così `errors.Is(err, ErrInsufficientFunds)` funziona. Non c'è più nessun `Status() int` nei tipi dell'app.
3. **`Status` a zero vale il primo valore del tag.** `Opened` ha `status:"201"` e non imposta mai il campo. Un comando con un solo status di successo scrive il tag e basta.
4. **I segnaposto di `.Confirm` usano i nomi del filo** (`{amount}`, `{to}`, `{id}`), gli stessi che l'utente vede nei flag e nel JSON. Il valore passa da `String()` quando c'è, quindi `Cents` mostra `25.00`.
5. **Gli importi sono testo decimale ovunque.** `Cents` ha `MarshalText` e `UnmarshalText`: `--amount 25.50` sulla CLI, `"amount":"25.50"` su HTTP e su MCP, e dentro restano centesimi interi. Testo sbagliato come `1.234` o `1e3` dà un 400 documentato.
6. **`Idempotency-Key` è facoltativa.** Chi la manda ottiene la deduplicazione, chi non la manda (la CLI, di solito) fa un bonifico nuovo a ogni chiamata. Nessun comportamento speciale nella CLI.
