module github.com/go-origo/origo/queue

go 1.27

// It needs core.QueueOption and commit.AcquireSQL, so it builds only in the
// workspace until a root release has them: see .github/workflows/release.yml.
require (
	github.com/go-origo/origo v0.3.1-0.20261217093755-1e2e0f548d97
	github.com/go-origo/origo/database/migrate v0.3.0
	github.com/go-origo/origo/database/postgres v0.3.0
	github.com/riverqueue/river v0.51.3
	github.com/riverqueue/river/riverdriver/riverdatabasesql v0.51.3
	github.com/riverqueue/river/rivertype v0.51.3
)

require (
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/pgx/v5 v5.13.0 // indirect
	github.com/jackc/puddle/v2 v2.2.3 // indirect
	github.com/lib/pq v1.12.3 // indirect
	github.com/mfridman/interpolate v0.2.0 // indirect
	github.com/pressly/goose/v3 v3.30.2 // indirect
	github.com/riverqueue/river/riverdriver v0.51.3 // indirect
	github.com/riverqueue/river/riverdriver/riverpgxv5 v0.51.3 // indirect
	github.com/riverqueue/river/rivershared v0.51.3 // indirect
	github.com/tidwall/gjson v1.20.0 // indirect
	github.com/tidwall/match v1.2.0 // indirect
	github.com/tidwall/pretty v1.2.1 // indirect
	github.com/tidwall/sjson v1.2.5 // indirect
	go.uber.org/multierr v1.11.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/text v0.44.0 // indirect
)
