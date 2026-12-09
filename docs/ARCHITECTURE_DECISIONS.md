# Architecture Decisions

Design decisions behind `origo`, covering the problem context, chosen design, and rejected alternatives.

---

## ADR-010: One Rule for HTTP Route Opt-Out

**Status**: Accepted

### Context

Channels mounted on the `web` server each had their own way to skip a route: `web` had both `DisableOpenAPI` and `OpenAPIPath: "-"`, `ws` used `Path: "-"`, and `mcp` used `Path: ""`.

### Decision

- Every HTTP route path setting follows one rule: `""` selects the channel's default route and `"-"` mounts no route.
- `web.OpenAPIPath` defaults to `/openapi.json` and `ws.Path` to `/ws`.
- `mcp.Path` defaults to no route because MCP over HTTP stays opt-in (fail closed), so `""` and `"-"` both leave it unmounted.
- `web.Config.DisableOpenAPI` is deprecated in favor of `OpenAPIPath: "-"`. It is still honored for one release.
- `web.Config.Docs` stays a `*DocsConfig` whose non-nil value enables the route, matching `CrossOrigin`.

### Rationale & Alternatives

- **Rejected: auto-mounting MCP at a default path**: it would expose tools over HTTP without an explicit choice.
- **Rejected: flattening `Docs` into `Docs bool` / `DocsPath` / `DocsRenderer`**: three top-level fields to save one `&`.
