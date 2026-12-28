// Package webhooke2e tests origo/webhook in an app with its database and queue, on SQLite and
// on PostgreSQL. It is a module of its own, never released, so that webhook does not require
// the drivers and the queue: .github/scripts/test-workspace.sh runs it.
package webhooke2e
