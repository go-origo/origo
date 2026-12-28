package tracing

import (
	"strings"
	"testing"
)

func TestSanitizeSQL(t *testing.T) {
	for query, want := range map[string]string{
		`SELECT * FROM "users" WHERE "email" = 'a@b.c' AND id = 42`: `SELECT * FROM "users" WHERE "email" = ? AND id = ?`,
		`SELECT a1 FROM t1 WHERE a = $1 AND b = ?2 AND c = :c`:      `SELECT a1 FROM t1 WHERE a = $1 AND b = ?2 AND c = :c`,
		`SELECT 'it''s', 1.5e-3, .5, 0x1F, 1_000, X'ff', N'x'`:      `SELECT ?, ?, ?, ?, ?, ?, ?`,
		`SELECT 'a\', 'x'`:                                    `SELECT ?, ?`,
		`SELECT E'a\'x', e'b'`:                                `SELECT ?, ?`,
		`SELECT $$x$$, $body$it's$body$, $1::int`:             `SELECT ?, ?, $1::int`,
		"SELECT 1 -- 'x'\nFROM t /* a /* 'b' */ c */ WHERE a": "SELECT ? \nFROM t   WHERE a",
		`SELECT arr[1:3], ARRAY['x'] FROM t`:                  `SELECT arr[?:?], ARRAY[?] FROM t`,
		`SELECT "it's ""x""" FROM t`:                          `SELECT "it's ""x""" FROM t`,
		"SELECT `a` FROM [t]":                                 "SELECT `a` FROM [t]",
	} {
		if got, ok := sanitizeSQL(query); !ok || got != want {
			t.Errorf("%s: got %q, %t, want %q", query, got, ok, want)
		}
	}
	for _, query := range []string{`SELECT 'x`, `SELECT "x`, `SELECT $$x`, `SELECT /* x`, `SELECT E'x\'`} {
		if got, ok := sanitizeSQL(query); ok {
			t.Errorf("%s: got %q, want a refusal", query, got)
		}
	}
}

func TestTableOf(t *testing.T) {
	for query, want := range map[string]string{
		`SELECT "id" FROM "orders" WHERE true`:                                      "orders",
		`SELECT (SELECT count(*) FROM "items") FROM "shop"."orders" JOIN x ON true`: "shop.orders",
		`SELECT extract(year FROM at) FROM ONLY orders`:                             "orders",
		`SELECT * FROM generate_series(1, 2)`:                                       "",
		`SELECT * FROM (SELECT * FROM orders) o`:                                    "",
		`SELECT 1`:                                                                  "",
		`INSERT INTO "orders" ("id") VALUES ($1)`:                                   "orders",
		`UPDATE orders SET a = 1`:                                                   "orders",
		`DELETE FROM orders`:                                                        "orders",
		`BEGIN`:                                                                     "",
	} {
		operation, _, _ := strings.Cut(query, " ")
		sql, _ := sanitizeSQL(query)
		if got := tableOf(operation, sql); got != want {
			t.Errorf("%s: got %q, want %q", query, got, want)
		}
	}
}

func FuzzSanitizeSQL(f *testing.F) {
	for _, s := range []string{"x", "it's", `\`, "$a$ /* -- ", `"`, "1e", "SELECT ("} {
		f.Add(s, "SELECT ")
	}
	f.Fuzz(func(t *testing.T, value, prefix string) {
		quoted := "'" + strings.ReplaceAll(value, "'", "''") + "'"
		if got, ok := sanitizeSQL("SELECT " + quoted + " FROM t"); !ok || got != "SELECT ? FROM t" {
			t.Errorf("%q: got %q, %t", value, got, ok)
		}
		got, ok := sanitizeSQL(prefix + quoted)
		if !ok {
			return
		}
		for _, operation := range []string{"SELECT", "INSERT", "UPDATE"} {
			tableOf(operation, got)
		}
		// Outside quoted identifiers, no literal is left.
		for i, part := range strings.Split(got, `"`) {
			if i%2 == 0 && strings.Contains(part, "'") {
				t.Errorf("%q: got %q", prefix+quoted, got)
			}
		}
	})
}
