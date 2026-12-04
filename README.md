# gowuwu

Un branch per versione. Ogni branch ha il design e il prototipo di quella versione nella radice, senza cartelle `prototypes/`.

| Branch | Cosa contiene |
| --- | --- |
| `main` | Sempre uguale all'ultima versione (oggi `v0.3.1`) |
| `v0.3.1` | v0.3 più middleware per canale, `auth.OptionalUser` e controllo fail-closed (questo README) |
| `v0.3` | Design in `IDEADX-0.3.md`, prototipo in `gowuwu/` e `example/` |
| `v0.2` | Design in `IDEADX.md` e `CONCEPTS.md`, prototipo in `gowuwu/`, `example/`, `playground/`, `checks/` |
| `v0.1` | Versione deprecata e prime esplorazioni: `prototypes/v0.1-deprecated/`, `prototypes/errtypes/`, `examples/` |

Una versione nuova parte dall'ultima (`v0.3.1` viene da `v0.3`) e `main` avanza solo con fast-forward, quindi `git diff v0.3..v0.3.1` mostra solo le modifiche di quella versione.
