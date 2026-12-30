// Package sqlitetest is a test-only module, never released, that runs
// database/migrate, database/search, cache/database, session/database, the
// database store of feature and the conversations of ai on database/sqlite through the workspace
// (.github/scripts/test-workspace.sh), so that no released module requires
// another's dependencies. The tests of database/search, of session/database, of
// feature, of ai, of hash.Encrypted columns and of an app with cache/database also run on
// PostgreSQL when ORIGO_TEST_POSTGRES_DSN is set, and those of database/search on
// Meilisearch when ORIGO_TEST_MEILISEARCH_URL is.
package sqlitetest
