// Package sqlitetest is a test-only module, never released, that runs
// database/migrate, cache/database, session/database and the database store of
// feature on database/sqlite through the workspace (.github/scripts/test-workspace.sh),
// so that no released module requires another's dependencies. The tests of
// session/database, of feature and of hash.Encrypted columns, and the one of an app with
// cache/database, also run on PostgreSQL when ORIGO_TEST_POSTGRES_DSN is set.
package sqlitetest
