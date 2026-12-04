# CLAUDE.md

Read [AGENTS.md](AGENTS.md) first — it is the single source of truth for repository architecture, coding standards, Go 1.27 invariants, performance rules, and verification commands.

## Claude-Specific Operational Notes

- **Verification gate before finishing**: Run `just check` (or `just ci` for cross-package, build, or error-handling changes) and confirm every check exits 0 before reporting completion.
- **Go 1.27 `Result[L]` rule**: Whenever invoking a generic command, middleware, or resolver returning `Result[L]` and returning `error`, assign to a local variable first (`out, err := f(ctx, in); return out, err`) and verify with `go test -gcflags="all=-N -l" -run TestErrorIdentity -count=1 ./...`.
- **No unrequested dependencies**: `go.mod` has zero external runtime dependencies. Do not add third-party modules unless explicitly requested.
- **Keep docs synchronized**: When changing public APIs, tags, validation rules, or channel behavior, update `README.md`, `ROADMAP.md`, and `docs/ARCHITECTURE_DECISIONS.md` as appropriate.
