# Open Questions

Punti ancora aperti sul design, che è `IDEADX-0.3.md`. I riferimenti a righe e sezioni sono a quel file. Quando ne decidiamo uno, si aggiorna `IDEADX-0.3.md` e si toglie la voce da qui.

## v0.3 / v0.3.1: Canali in `gowuwu.New(...)` o dentro `App`?

Riferimento: `IDEADX-0.3.md` (sezione 10.3) e il prototipo in questo branch.

Oggi in v0.3 / v0.3.1 i metodi dei canali (`HTTP`, `CLI`, `MCP`, `WithHTTP`, `WithCLI`, `WithMCP`) stanno su `gowuwu.Core`, mentre i canali veri (`web.New`, `cli.New`, `mcp.New`) si passano a `gowuwu.New(App{...}, ...)`.

**Il problema:**
- Scrivere `.MCP(...)` o `.WithMCP(...)` compila anche se l'app non ha passato `mcp.New(...)` a `gowuwu.New(...)`: l'errore arriva solo a `Build()` / avvio.
- La configurazione è divisa in due posti: le estensioni dentro la struct `App{...}`, i canali come argomenti variadici di `gowuwu.New(...)`.

**Alternativa (canali embeddati in `App`, come le estensioni):**
```go
type App struct {
	gowuwu.Core[App]
	web.Routes[App]
	cli.CommandLine[App]
	mcp.Tools[App]
	auth.Auth[App]
}
```

- **Pro:** `.MCP(...)` e `.WithMCP(...)` non compilano proprio se il canale non è nell'`App`; configurazione unificata in un solo posto (`App{...}`); autocompletamento pulito solo sui canali attivi.
- **Contro:**
  1. **Collisione sui nomi in Go:** non si può chiamare il tipo `Channel` su tutti i package (due campi `Channel` in `App` non compilano) né `HTTP` se il metodo si chiama `HTTP(...)` (il campo collide col metodo); servono nomi distinti come `web.Routes[App]`, `cli.CommandLine[App]`, `mcp.Tools[App]`.
  2. **Meno flessibilità nei test/binari:** con un solo `app.App` oggi si può avviare un test solo HTTP o un binario solo CLI passando solo quel canale a `app.New(...)`; con i canali nella struct `App`, i canali diventano fissi nel tipo.
  3. **Estensioni e `Chain`:** dentro `Chain(func(chain *gowuwu.App) { ... })` un'estensione vede `*gowuwu.App` (senza i canali embeddati), quindi non potrebbe usare `.WithMCP(...)` senza una primitiva nel core.
  4. **Più boilerplate generico:** ogni canale richiede il parametro `[App]` sia nella dichiarazione di `App` sia in `New`.

