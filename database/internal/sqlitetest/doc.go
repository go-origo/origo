// Package sqlitetest is a test-only module, never released, that runs
// database/migrate, cache/database and session/database on database/sqlite
// through the workspace (.github/scripts/test-workspace.sh), so that no released
// module requires another's dependencies. The session/database tests, and the one of
// an app with cache/database, also run on PostgreSQL when ORIGO_TEST_POSTGRES_DSN is
// set.
package sqlitetest
