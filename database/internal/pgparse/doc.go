// Package pgparse holds the differential tests of the database compiler
// against PostgreSQL's own parser (libpg_query through cgo). It is a separate,
// unpublished module so neither cgo nor pg_query reaches the root module or the
// postgres driver; it builds in the workspace of test-workspace.sh.
package pgparse
