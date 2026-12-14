package plan

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

type bench struct {
	ID        int64
	UserID    int64
	Title     string
	Published bool
	Votes     int64
	Meta      meta `db:",json"`
	CreatedAt time.Time
}

type meta struct {
	Every time.Duration `json:"every"`
}

func TestWarmColumnLookupAllocs(t *testing.T) {
	d, err := DescribeModel(reflect.TypeFor[bench]())
	if err != nil {
		t.Fatal(err)
	}
	q := ForModel(d, nil)
	if n := testing.AllocsPerRun(100, func() { _ = q.column("where", "votes") }); n != 0 {
		t.Fatalf("warm column lookup allocates %v times", n)
	}
	if n := testing.AllocsPerRun(100, func() { _, _ = DescribeModel(reflect.TypeFor[bench]()) }); n != 0 {
		t.Fatalf("warm descriptor lookup allocates %v times", n)
	}
}

func TestDescribeConcurrentFirstUse(t *testing.T) {
	type fresh struct {
		ID    int64
		Title string
	}
	done := make(chan *Desc, 16)
	for range 16 {
		go func() { d, _ := DescribeModel(reflect.TypeFor[fresh]()); done <- d }()
	}
	first := <-done
	for range 15 {
		if d := <-done; d != first {
			t.Fatal("descriptor published twice")
		}
	}
}

func TestJSONColumnRoundTrip(t *testing.T) {
	v, err := JSONValue(meta{Every: 90 * time.Second})
	if err != nil || v != `{"every":"1m30s"}` {
		t.Fatalf("JSONValue = %v, %v", v, err)
	}
	var m meta
	if err := (jsonColumn{reflect.ValueOf(&m).Elem()}).Scan([]byte(`{"every":"2s"}`)); err != nil || m.Every != 2*time.Second {
		t.Fatalf("scan = %+v, %v", m, err)
	}
	if err := (jsonColumn{reflect.ValueOf(&m).Elem()}).Scan(nil); err == nil {
		t.Fatal("NULL into a struct json field succeeded")
	}
	var p *meta
	if err := (jsonColumn{reflect.ValueOf(&p).Elem()}).Scan(nil); err != nil || p != nil {
		t.Fatalf("NULL into a pointer = %v, %v", p, err)
	}
}

func TestPredicateErrorNotMutatedAcrossModels(t *testing.T) {
	bad := Compare(OpEq, "a b", 1)
	d, _ := DescribeModel(reflect.TypeFor[bench]())
	_ = ForModel(d, nil).Where(bad)
	if e := bad.Err().(*Error); e.Model != "" {
		t.Fatalf("shared predicate error mutated: %q", e.Model)
	}
}

// FuzzIdentifiers checks that no column name outside the grammar reaches SQL
// and that every accepted one is emitted quoted, intact.
func FuzzIdentifiers(f *testing.F) {
	for _, s := range []string{"id", "posts.id", "a b", `x"; DROP TABLE t; --`, "é", "a.b.c", "", "_", "1a", "a/**/b"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, name string) {
		st, err := Table("posts").Where(Compare(OpEq, name, 1)).Order(name, true).SelectStmt(All)
		if err != nil {
			if !errors.Is(err, ErrInvalidIdentifier) && !errors.Is(err, ErrUnknownColumn) {
				t.Fatalf("unexpected error kind: %v", err)
			}
			return
		}
		if strings.ContainsAny(name, "\"';-/* \t\n\x00()") {
			t.Fatalf("accepted %q", name)
		}
		if len(st.Args) != 1 || !strings.Contains(st.SQL, `"`+strings.ReplaceAll(name, ".", `"."`)+`" = $1`) {
			t.Fatalf("SQL %q for %q", st.SQL, name)
		}
	})
}

// FuzzPatterns checks literal search escaping: the bound pattern, unescaped,
// is the input.
func FuzzPatterns(f *testing.F) {
	for _, s := range []string{"50%", `a\_b`, "plain", `\\%%__`} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		esc := EscapeLike(s)
		var out strings.Builder
		for i := 0; i < len(esc); i++ {
			c := esc[i]
			if c == '%' || c == '_' {
				t.Fatalf("unescaped wildcard in %q", esc)
			}
			if c == '\\' {
				i++
				c = esc[i]
			}
			out.WriteByte(c)
		}
		if out.String() != s {
			t.Fatalf("EscapeLike(%q) = %q", s, esc)
		}
	})
}

func BenchmarkCompile(b *testing.B) {
	d, _ := DescribeModel(reflect.TypeFor[bench]())
	b.Run("table", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, _ = Table("posts").Select("id", "title").
				Where(Compare(OpEq, "published", true), Group(OpOr, []Predicate{Compare(OpGT, "votes", 100), Null(OpIsNull, "hidden_at")})).
				Order("id", true).Limit(10).SelectStmt(All)
		}
	})
	b.Run("model", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, _ = ForModel(d, nil).Where(Compare(OpEq, "published", true), Compare(OpGT, "votes", 100)).
				Order("id", false).SelectStmt(All)
		}
	})
	b.Run("in1000", func(b *testing.B) {
		ids := make([]any, 1000)
		for i := range ids {
			ids[i] = int64(i)
		}
		b.ReportAllocs()
		for b.Loop() {
			_, _ = Table("posts").Where(List(OpIn, "id", append([]any(nil), ids...))).SelectStmt(All)
		}
	})
	b.Run("branch16", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			q := Table("posts")
			for range 16 {
				q = q.Where(Compare(OpEq, "a", 1))
			}
			_, _ = q.SelectStmt(All)
		}
	})
}

type (
	namedKey      int64
	namedKeyModel struct {
		ID   namedKey
		Name string
	}
	stringKeyModel struct {
		ID   string
		Name string
	}
)

// TestNamedIntegerKeyIsGenerated: AutoID goes by kind, so type UserID int64
// is a generated key like int64, and a zero one is left to the database.
func TestNamedIntegerKeyIsGenerated(t *testing.T) {
	for typ, want := range map[reflect.Type]bool{
		reflect.TypeFor[namedKeyModel]():  true,
		reflect.TypeFor[stringKeyModel](): false,
	} {
		d, err := DescribeModel(typ)
		if err != nil {
			t.Fatal(err)
		}
		if got := d.Columns[d.PK].AutoID; got != want {
			t.Errorf("%v: AutoID = %v, want %v", typ, got, want)
		}
	}
}
