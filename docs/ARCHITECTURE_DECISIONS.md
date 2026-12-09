# Architecture Decisions

Design decisions behind `origo`, covering the problem context, chosen design, and rejected alternatives.

---

## ADR-010: Channel Config Numbers: `0` = Default, Sentinel = Disabled, Other Negatives = Error

**Status**: Accepted

### Context

Channel constructors rewrote every `<= 0` size, count or duration to its default. A negative value that was clearly a mistake (`web.Config{MaxBodyBytes: -1}`) was accepted silently, some timeouts could not be turned off at all, and `0` meant "default" for most fields but "no limit" for `web.Config.WriteTimeout`. `grpc` alone rejected negative message sizes. See issue #3.

### Decision

- **`0` always selects the documented default**, so zero-value configs keep their behaviour.
- **Exported sentinels disable a timeout where "unlimited" is safe**: `web.NoTimeout` (`-1`) for `ReadTimeout`, `WriteTimeout`, `IdleTimeout`; `ws.NoTimeout` (`-1`) for `IdleTimeout` (also stops pings) and `WriteTimeout`. The sentinel reaches `http.Server` or the connection as `0`.
- **Every other negative fails `Build()`**: `Attach` returns one field-specific error per bad field (`web: MaxBodyBytes must be nonnegative`), joined with `errors.Join`. `New` keeps its no-error signature.
- **Limits guarding against resource exhaustion cannot be disabled**: `web` `ReadHeaderTimeout` (slowloris), `MaxBodyBytes`, `ShutdownTimeout`; `ws` `MaxMessageBytes`, `MaxInFlight`; `mcp` `SessionTTL`; `grpc` `ShutdownTimeout`.
- **Documented exception**: `web.Config.WriteTimeout` defaults to no limit so streams and WebSockets stay open; `NoTimeout` is accepted there too.

### Rationale & Alternatives

- **Rejected: negative means unlimited**: any accidental negative would silently remove a limit, the opposite of fail-closed.
- **Rejected: returning an error from `New`**: would break every caller; `Attach` already runs during `Build()`, where configuration errors belong.
- **Deferred**: unbounded variants of the exhaustion guards, as a separate opt-in if requested.
