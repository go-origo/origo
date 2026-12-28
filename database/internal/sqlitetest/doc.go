// Package sqlitetest is a test-only module, never released, that runs
// database/migrate, database/search, cache/database, session/database and the database
// store of feature on database/sqlite through the workspace
// (.github/scripts/test-workspace.sh), so that no released module requires another's
// dependencies. The tests of database/search, session/database, feature and
// hash.Encrypted columns, and the one of an app with cache/database, also run on
// PostgreSQL when ORIGO_TEST_POSTGRES_DSN is set, and those of database/search on
// Meilisearch when ORIGO_TEST_MEILISEARCH_URL is.
package sqlitetest
