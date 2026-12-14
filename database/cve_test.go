package db_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"reflect"
	"testing"

	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/model"
)

// Regression tests for injection classes that hit other ORMs. Each test
// names the advisory and checks that the same input shape cannot change the
// structure of an origo statement: names are identifiers or errors, values
// are bound parameters, and raw fragments stay in their place.
//
// Not covered here: Django CVE-2022-34265 (Trunc kind / Extract lookup_name)
// has no counterpart, since no origo API takes an SQL keyword as a string
// (direction, join kind and lock mode are methods). Prisma has no CVE for
// $queryRawUnsafe; its misuse, raw SQL built from input, is what origo-check
// reports for a non-constant db.Raw (see cmd/origo-check TestDBFindings).

// toSQLErr compiles q and returns the error, failing when it compiles.
func toSQLErr(t *testing.T, q db.Builder) error {
	t.Helper()
	sql, _, err := q.ToSQL()
	if err == nil {
		t.Fatalf("compiled %q", sql)
	}
	return err
}

// Django CVE-2022-28346: column aliases in annotate(), aggregate() and
// extra() reached SQL unquoted.
func TestCVE_2022_28346_DjangoAliases(t *testing.T) {
	aliases := []string{`x" FROM users; --`, "a b", "x;", "", `"`, "1x", "a.b"}
	for _, a := range aliases {
		for name, q := range map[string]db.Builder{
			"SelectAs":    db.Table("posts").SelectAs("id", a),
			"SelectCount": db.Table("posts").SelectCount("id", a),
			"SelectSum":   db.Table("posts").SelectSum("votes", a),
			"SelectRaw":   db.Table("posts").SelectRaw(db.Raw("1"), a),
		} {
			if a == "" && name != "SelectRaw" {
				continue // no alias writes no text; only SelectRaw requires one
			}
			if err := toSQLErr(t, q); !errors.Is(err, db.ErrInvalidIdentifier) && !errors.Is(err, db.ErrInvalidQuery) {
				t.Errorf("%s alias %q: %v", name, a, err)
			}
		}
	}
	if _, _, err := model.Query[User]().WithCount(`posts" FROM users; --`).ToSQL(); err == nil {
		t.Error("WithCount took an injected relation name")
	}
}

// Django CVE-2024-42005 (JSON object keys as values() aliases) and
// CVE-2019-14234 (JSONField/HStoreField key transforms): a key path became
// SQL. Column names here are identifiers only, so a path is refused.
func TestCVE_2024_42005_DjangoJSONKeys(t *testing.T) {
	for _, path := range []string{"data->>'role'", "data->'a'", `data#>>'{a,b}'`, "data['a']", `data->>'x') OR ('1'='1`} {
		if err := toSQLErr(t, db.Table("users").Where(db.Eq(path, "admin"))); !errors.Is(err, db.ErrInvalidIdentifier) {
			t.Errorf("Where %q: %v", path, err)
		}
		if err := toSQLErr(t, db.Table("users").Select(path)); !errors.Is(err, db.ErrInvalidIdentifier) {
			t.Errorf("Select %q: %v", path, err)
		}
	}
	rec := &recorder{}
	h := newHarness(t, rec, nil)
	err := h.run(func(ctx context.Context) error {
		_, err := db.Table("users").Where(db.Eq("id", 1)).Update(ctx, db.Values{"name = 'x', is_admin": true})
		return err
	})
	if !errors.Is(err, db.ErrInvalidIdentifier) || len(rec.statements()) != 0 {
		t.Fatalf("Update with an injected key: %v, ran %q", err, rec.statements())
	}
}

// Django CVE-2021-35042 (unsanitized QuerySet.order_by() input), the class
// behind most ORDER BY injections: a sort key from the request is a name, or
// an error, never SQL.
func TestCVE_2021_35042_DjangoOrderBy(t *testing.T) {
	for _, key := range []string{"id DESC", "id; DROP TABLE posts", "(SELECT password FROM users LIMIT 1)", "1", `id"--`, "random()", "id,title"} {
		if err := toSQLErr(t, db.Table("posts").OrderBy(key)); !errors.Is(err, db.ErrInvalidIdentifier) {
			t.Errorf("OrderBy %q: %v", key, err)
		}
		if _, _, err := model.Query[Post]().OrderByDesc(key).ToSQL(); err == nil {
			t.Errorf("model OrderByDesc %q compiled", key)
		}
	}
	// A valid name outside the model is refused too, with a suggestion.
	if _, _, err := model.Query[Post]().OrderBy("password").ToSQL(); !errors.Is(err, db.ErrUnknownColumn) {
		t.Errorf("model OrderBy of a foreign column: %v", err)
	}
}

// Laravel CVE-2021-21263: an array where a scalar was expected added
// bindings and shifted the following ones. A Go value is one parameter,
// whatever its shape, so later conditions keep their placeholders.
func TestCVE_2021_21263_LaravelArrayBindings(t *testing.T) {
	var body struct{ ID any }
	if err := json.Unmarshal([]byte(`{"ID": [1, "1 OR 1=1"]}`), &body); err != nil {
		t.Fatal(err)
	}
	sql, args, err := db.Table("posts").
		Where(db.Eq("id", body.ID), db.Eq("user_id", 7)).
		WhereRaw(db.Raw("votes > ?", body.ID)).
		Where(db.In("title", body.ID, "b")).
		ToSQL()
	if err != nil {
		t.Fatal(err)
	}
	want := `SELECT * FROM "posts" WHERE "id" = $1 AND "user_id" = $2 AND (votes > $3) AND "title" IN ($4, $5)`
	if sql != want || len(args) != 5 || args[1] != 7 || args[4] != "b" {
		t.Fatalf("SQL  = %s\nwant = %s\nargs = %#v", sql, want, args)
	}
}

// Rails CVE-2013-0155: JSON null and [null] passed nil checks and became
// IS NULL, and an empty hash removed the WHERE, so a password reset matched
// rows without a token. Nil is never a value here and a condition is never
// empty.
func TestCVE_2013_0155_RailsNullAndEmptyConditions(t *testing.T) {
	for _, in := range []string{`{"Token": null}`, `{"Token": [null]}`, `{"Token": []}`} {
		var body struct{ Token any }
		if err := json.Unmarshal([]byte(in), &body); err != nil {
			t.Fatal(err)
		}
		var p db.Predicate
		if list, ok := body.Token.([]any); ok {
			p = db.In("reset_token", list...)
		} else {
			p = db.Eq("reset_token", body.Token)
		}
		if err := toSQLErr(t, db.Table("users").Where(p)); !errors.Is(err, db.ErrInvalidPredicate) {
			t.Errorf("token %s: %v", in, err)
		}
	}
	var none *string
	if err := toSQLErr(t, db.Table("users").Where(db.Eq("reset_token", none))); !errors.Is(err, db.ErrInvalidPredicate) {
		t.Errorf("typed nil: %v", err)
	}
	for name, q := range map[string]db.Builder{
		"Where()": db.Table("users").Where(),
		"And()":   db.Table("users").Where(db.And()),
		"Or()":    db.Table("users").Where(db.Or()),
	} {
		if err := toSQLErr(t, q); !errors.Is(err, db.ErrInvalidPredicate) {
			t.Errorf("%s: %v", name, err)
		}
	}
	rec := &recorder{}
	h := newHarness(t, rec, nil)
	err := h.run(func(ctx context.Context) error {
		_, err := db.Table("users").Update(ctx, db.Values{"password": "x"})
		return err
	})
	if !errors.Is(err, db.ErrMissingWhere) || len(rec.statements()) != 0 {
		t.Fatalf("Update without Where: %v, ran %q", err, rec.statements())
	}
}

// Rails CVE-2023-22794: comments passed to annotate() and optimizer_hints()
// were escaped insufficiently and closed early. Fragments and names refuse
// comment syntax outright.
func TestCVE_2023_22794_RailsComments(t *testing.T) {
	for _, s := range []string{"votes > 1 /* x */", "votes > 1 -- x", "votes /*/ > 1", "votes > 1 --"} {
		if err := toSQLErr(t, db.Table("posts").WhereRaw(db.Raw(s))); !errors.Is(err, db.ErrInvalidQuery) {
			t.Errorf("Raw %q: %v", s, err)
		}
	}
	for _, name := range []string{"posts/**/", "posts--", "posts/*"} {
		if err := toSQLErr(t, db.Table(name)); !errors.Is(err, db.ErrInvalidIdentifier) {
			t.Errorf("Table %q: %v", name, err)
		}
	}
}

// GORM CVE-2019-15562 (disputed: GORM treats its string conditions as
// trusted): incomplete parentheses in a condition reached SQL. A fragment
// must be one balanced group, and names cannot hold parentheses.
func TestCVE_2019_15562_GORMParentheses(t *testing.T) {
	for _, s := range []string{"1 = 1) OR (1 = 1", "(1 = 1", "1 = 1)", ") OR true OR ("} {
		if err := toSQLErr(t, db.Table("posts").WhereRaw(db.Raw(s))); !errors.Is(err, db.ErrInvalidQuery) {
			t.Errorf("Raw %q: %v", s, err)
		}
	}
	if err := toSQLErr(t, db.Table("posts").Where(db.Eq("id) OR (1", 1))); !errors.Is(err, db.ErrInvalidIdentifier) {
		t.Errorf("column with parentheses: %v", err)
	}
}

// Sequelize CVE-2023-25813: replacements were substituted inside the
// output of earlier escaping, so a value holding placeholder syntax became
// SQL. Placeholders are numbered once, from the developer's text, and values
// never enter the text.
func TestCVE_2023_25813_SequelizeReplacements(t *testing.T) {
	compile := func(title, body any) (string, []any) {
		t.Helper()
		sql, args, err := db.Table("posts").
			Where(db.Eq("title", title)).
			WhereRaw(db.Raw("note = 'a ? b' AND body = ?", body)).
			ToSQL()
		if err != nil {
			t.Fatal(err)
		}
		return sql, args
	}
	plain, _ := compile("x", "y")
	for _, v := range []string{"?", "$1", ":title", "??", "' OR '1'='1", "$$; DROP TABLE posts; $$", `\'`} {
		sql, args := compile(v, v)
		if sql != plain {
			t.Errorf("value %q changed the SQL to %s", v, sql)
		}
		if !reflect.DeepEqual(args, []any{v, v}) {
			t.Errorf("value %q bound as %#v", v, args)
		}
	}
	if want := `SELECT * FROM "posts" WHERE "title" = $1 AND (note = 'a ? b' AND body = $2)`; plain != want {
		t.Errorf("SQL  = %s\nwant = %s", plain, want)
	}
}

// Knex CVE-2016-20018 and TypeORM CVE-2022-33171 (disputed): an object
// decoded from JSON where an id was expected turned into operators or query
// options. Here an object is one bound value, which the database rejects for
// the column's type, and model.Find refuses a key of the wrong type before
// any SQL.
func TestCVE_2016_20018_KnexObjectWhereScalar(t *testing.T) {
	var body struct{ ID any }
	if err := json.Unmarshal([]byte(`{"ID": {"$ne": 0, "where": {"1": 1}}}`), &body); err != nil {
		t.Fatal(err)
	}
	sql, args, err := db.Table("users").Where(db.Eq("id", body.ID)).ToSQL()
	if err != nil {
		t.Fatal(err)
	}
	if sql != `SELECT * FROM "users" WHERE "id" = $1` || len(args) != 1 {
		t.Fatalf("SQL %s, args %#v", sql, args)
	}

	rec := &recorder{}
	h := newHarness(t, rec, nil)
	err = h.run(func(ctx context.Context) error {
		_, err := model.Find[Post](ctx, body.ID)
		return err
	})
	if err == nil || len(rec.statements()) != 0 {
		t.Fatalf("Find with an object id: %v, ran %q", err, rec.statements())
	}
}
