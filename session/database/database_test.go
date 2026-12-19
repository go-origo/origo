package database_test

import (
	"strings"
	"testing"

	"github.com/go-origo/origo/database/schema"
	"github.com/go-origo/origo/session/database"
)

func TestTableName(t *testing.T) {
	for _, table := range []string{"", "sessions", "auth.sessions"} {
		if _, err := database.Driver.Open(table, ""); err != nil || database.Driver.Validate(table) != nil {
			t.Errorf("Open(%q) = %v", table, err)
		}
	}
	for _, table := range []string{"a.b.c", `x"; DROP TABLE users; --`, "1s", "a.", "."} {
		_, err := database.Driver.Open(table, "")
		if verr := database.Driver.Validate(table); err == nil || verr == nil || strings.Contains(err.Error(), "DROP") {
			t.Errorf("Open(%q) = %v, want an error that does not quote it", table, err)
		}
	}
}

func TestTable(t *testing.T) {
	stmts, err := schema.SQL("sessions", database.Table)
	if err != nil {
		t.Fatal(err)
	}
	sql := strings.Join(stmts, ";\n")
	for _, want := range []string{`"id" text`, "UNIQUE", `"payload" bytea`, `"expires_at" timestamptz`, "sessions_user_id_index", "sessions_expires_at_index"} {
		if !strings.Contains(sql, want) {
			t.Errorf("Table SQL lacks %q:\n%s", want, sql)
		}
	}
}
