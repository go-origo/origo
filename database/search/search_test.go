package search

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/model"
)

type sku string

func (s sku) MarshalText() ([]byte, error) { return []byte("sku-" + string(s)), nil }

type Product struct {
	ID       int64
	Title    string    `search:"text,weight=3"`
	Subtitle *string   `search:" text , sortable "`
	Code     sku       `search:"prefix,filterable"`
	Price    float64   `search:"filterable,sortable"`
	Stock    uint32    `search:"filterable"`
	Hidden   bool      `search:"filterable"`
	AddedAt  time.Time `search:"sortable"`
	Notes    string
}

type (
	NoText struct {
		ID   int64
		Rank int `search:"filterable"`
	}
	BadOption struct {
		ID    int64
		Title string `search:"txt"`
	}
	BadWeight struct {
		ID    int64
		Title string `search:"text,weight=0"`
	}
	LoneWeight struct {
		ID    int64
		Title string `search:"text"`
		Rank  int    `search:"weight=2"`
	}
	TwoMatches struct {
		ID    int64
		Title string `search:"text,prefix"`
	}
	TextNumber struct {
		ID   int64
		Rank int `search:"text"`
	}
	TextKey struct {
		ID    string `search:"text"`
		Title string `search:"text"`
	}
	NotColumn struct {
		ID    int64
		Title string `search:"text"`
		Extra string `db:"-" search:"text"`
	}
	BadScope struct {
		ID    int64
		Title string `search:"text"`
	}
	JSONColumn struct {
		ID    int64
		Title string `search:"text"`
		Tags  string `db:",json" search:"filterable"`
	}
	LogLine struct {
		ID   int64
		Text string `search:"text"`
	}
)

func (BadScope) SearchIndexed(q db.Builder) db.Builder { return q }

func (LogLine) TableName() string { return "audit.log_lines" }

func TestDeclare(t *testing.T) {
	ixs, err := declare(Config{Prefix: "shop_", Models: []Model{Of[Product](), Of[LogLine]()}})
	if err != nil {
		t.Fatal(err)
	}
	if ixs[0].Name != "shop_products" || ixs[1].Name != "shop_audit_log_lines" {
		t.Errorf("indexes %s and %s", ixs[0].Name, ixs[1].Name)
	}
	fields := slices.Clone(ixs[0].Fields)
	for i := range fields {
		fields[i].path = nil
	}
	want := []Field{
		{Column: "title", Match: Contains, Weight: 3},
		{Column: "subtitle", Match: Contains, Weight: 1, Sort: true},
		{Column: "code", Match: Prefix, Weight: 1, Filter: true},
		{Column: "price", Weight: 1, Filter: true, Sort: true},
		{Column: "stock", Weight: 1, Filter: true},
		{Column: "hidden", Weight: 1, Filter: true},
		{Column: "added_at", Weight: 1, Sort: true},
	}
	if !reflect.DeepEqual(fields, want) {
		t.Errorf("fields = %+v", fields)
	}
	if text := ixs[0].Text(); len(text) != 3 {
		t.Errorf("Text = %+v", text)
	}
	d, err := ixs[0].document(reflect.ValueOf(Product{ID: 7, Title: "Tea", Code: "x", Price: 1.5, Stock: 3, AddedAt: time.Unix(60, 5)}))
	wantDoc := Document{Key: int64(7), Values: map[string]any{
		"id": int64(7), "title": "Tea", "subtitle": nil, "code": "sku-x", "price": 1.5, "stock": uint64(3), "hidden": false, "added_at": int64(60),
	}}
	if err != nil || !reflect.DeepEqual(d, wantDoc) {
		t.Errorf("document = %+v, %v", d, err)
	}
}

func TestDeclareRejects(t *testing.T) {
	for _, tt := range []struct {
		model Model
		want  string
	}{
		{Of[NoText](), "nothing to search"},
		{Of[BadOption](), `BadOption.Title: the search tag: "txt" is not one of`},
		{Of[BadWeight](), `"weight=0" is not one of`},
		{Of[LoneWeight](), "a weight needs text or prefix"},
		{Of[TwoMatches](), "use one of text and prefix"},
		{Of[TextNumber](), "need a string field"},
		{Of[TextKey](), "the key is not text"},
		{Of[NotColumn](), "NotColumn.Extra has a search tag but is not a column"},
		{Of[JSONColumn](), "a JSON column cannot be searched"},
		{Of[BadScope](), "BadScope.SearchIndexed must be func(q model.Builder[search.BadScope]) model.Builder[search.BadScope]"},
		{Of[int](), "struct"},
		{Model{}, "use search.Of[T]()"},
	} {
		if _, err := declare(Config{Models: []Model{tt.model}}); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("error %v, want %q", err, tt.want)
		}
	}
	if _, err := declare(Config{Models: []Model{Of[LogLine](), Of[LogLine]()}}); err == nil || !strings.Contains(err.Error(), "same index") {
		t.Errorf("a repeated model: %v", err)
	}
}

type closer struct {
	discard
	closed *bool
}

func (c closer) Close() error { *c.closed = true; return nil }

func TestConfig(t *testing.T) {
	const url = "https://:SECRET@search.example.com"
	var opened string
	closed := false
	custom := Driver{
		Name: "custom",
		Open: func(url string) (Engine, error) { opened = url; return closer{closed: &closed}, nil },
		Validate: func(url string) error {
			if url == "" {
				return errors.New("SEARCH_URL is empty")
			}
			return nil
		},
		Deploy: func(string) []string { return []string{"warned"} },
	}
	app := func(env map[string]string, set func(*Config)) error {
		c, err := origo.New(origo.Options[core.App]{
			Env: origo.NewEnv(env),
			Configure: func(cfg *origo.Config, _ *origo.Env) {
				s := origo.Section[Config](cfg)
				s.Models, s.Drivers = []Model{Of[Product]()}, []Driver{custom}
				if set != nil {
					set(s)
				}
			},
		})
		if err != nil {
			return err
		}
		return c.Close(context.Background())
	}
	for name, tt := range map[string]struct {
		env  map[string]string
		set  func(*Config)
		want string
	}{
		"database by default": {},
		"discard":             {env: map[string]string{"SEARCH_DRIVER": "discard"}},
		"driver":              {env: map[string]string{"SEARCH_DRIVER": "custom", "SEARCH_URL": url, "SEARCH_PREFIX": "a-b_1"}},
		"engine":              {env: map[string]string{"SEARCH_DRIVER": "nope"}, set: func(c *Config) { c.Engine = discard{} }},
		"unknown driver":      {env: map[string]string{"SEARCH_DRIVER": url}, want: "SEARCH_DRIVER must be one of database, discard, custom"},
		"driver without URL":  {env: map[string]string{"SEARCH_DRIVER": "custom"}, want: "SEARCH_URL is empty"},
		"prefix":              {env: map[string]string{"SEARCH_PREFIX": "a/b"}, want: "SEARCH_PREFIX must be"},
		"timeout":             {env: map[string]string{"SEARCH_TIMEOUT": "0s"}, want: "SEARCH_TIMEOUT must be positive"},
		"nil Open":            {env: map[string]string{"SEARCH_DRIVER": "x"}, set: func(c *Config) { c.Drivers = []Driver{{Name: "x"}} }, want: "nil Open"},
		"model":               {set: func(c *Config) { c.Models = []Model{Of[NoText]()} }, want: "nothing to search"},
	} {
		err := app(tt.env, tt.set)
		if tt.want == "" && err != nil || tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
			t.Errorf("%s: %v, want %q", name, err, tt.want)
		}
		if err != nil && strings.Contains(err.Error(), "SECRET") {
			t.Errorf("%s: the error quotes SEARCH_URL: %v", name, err)
		}
	}
	if opened != url || !closed {
		t.Errorf("the driver got %q, closed %v", opened, closed)
	}
}

func TestOutsideAnApp(t *testing.T) {
	ctx := context.Background()
	if _, err := Query[Product]("x").Get(ctx); err == nil {
		t.Error("Get worked without an app")
	}
	if err := Sync(ctx, Product{}); err == nil {
		t.Error("Sync worked without an app")
	}
}

// A Builder shared by two searches keeps its own conditions.
func TestBuilderIsImmutable(t *testing.T) {
	base := Query[Product]("tea").Where(db.Eq("price", 1)).OrderBy("price").With("a")
	one, two := base.Where(db.Eq("stock", 1)).OrderBy("id").With("b"), base.Where(db.Eq("hidden", true)).OrderByDesc("added_at").With("c")
	if len(base.where) != 1 || len(base.orders) != 1 || len(base.with) != 1 {
		t.Error("the base changed")
	}
	if one.orders[1].Column != "id" || two.orders[1].Column != "added_at" || one.with[1] != "b" || two.with[1] != "c" {
		t.Errorf("the searches share their conditions: %+v, %+v", one, two)
	}
}

func TestKeys(t *testing.T) {
	type UintKey struct {
		ID    uint8
		Title string `search:"text"`
	}
	ix, err := Of[Product]().source.declare("")
	if err != nil {
		t.Fatal(err)
	}
	if keys, err := ix.keys([]string{"42", "-1"}); err != nil || !slices.Equal(keys, []any{int64(42), int64(-1)}) {
		t.Errorf("keys = %#v, %v", keys, err)
	}
	if _, err := ix.keys([]string{"private"}); err == nil || strings.Contains(err.Error(), "private") {
		t.Errorf("a key that is not a number: %v", err)
	}
	if ix, err = Of[UintKey]().source.declare(""); err != nil {
		t.Fatal(err)
	}
	if keys, err := ix.keys([]string{"200"}); err != nil || !slices.Equal(keys, []any{uint8(200)}) {
		t.Errorf("keys = %#v, %v", keys, err)
	}
	if _, err := ix.keys([]string{"300"}); err == nil {
		t.Error("a key out of range was accepted")
	}
}

func TestFilterValues(t *testing.T) {
	filters := func(p db.Predicate) ([]Filter, error) {
		var out []Filter
		cs, _ := p.Comparisons()
		for _, c := range cs {
			var err error
			if out, err = filter(out, c); err != nil {
				return nil, err
			}
		}
		return out, nil
	}
	got, err := filters(db.And(
		db.Eq("a", sku("x")), db.Ne("b", true), db.LT("c", 1), db.LTE("d", float32(0.5)), db.GT("e", time.Unix(9, 0)),
		db.GTE("f", uint(3)), db.In("g", "x", "y"), db.NotIn("h", 1), db.IsNull("i"), db.NotNull("j"), db.Between("k", 1, 2),
	))
	want := []Filter{
		{Column: "a", Op: Equal, Value: "sku-x"},
		{Column: "b", Op: NotEqual, Value: true},
		{Column: "c", Op: Less, Value: int64(1)},
		{Column: "d", Op: LessOrEqual, Value: 0.5},
		{Column: "e", Op: Greater, Value: int64(9)},
		{Column: "f", Op: GreaterOrEqual, Value: uint64(3)},
		{Column: "g", Op: In, Values: []any{"x", "y"}},
		{Column: "h", Op: NotIn, Values: []any{int64(1)}},
		{Column: "i", Op: Equal},
		{Column: "j", Op: NotEqual},
		{Column: "k", Op: GreaterOrEqual, Value: int64(1)},
		{Column: "k", Op: LessOrEqual, Value: int64(2)},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("filters = %+v, %v", got, err)
	}
	if _, err := filters(db.Eq("a", []byte("private"))); !errors.Is(err, ErrInvalidQuery) || strings.Contains(err.Error(), "private") {
		t.Errorf("a value no document holds: %v", err)
	}
}

func TestAffected(t *testing.T) {
	ix, err := Of[Product]().source.declare("")
	if err != nil {
		t.Fatal(err)
	}
	if !ix.affected(nil) || !ix.affected([]string{"notes", "title"}) || ix.affected([]string{"notes", "updated_at"}) {
		t.Error("affected does not follow the tags")
	}
	ix.scoped = true
	if !ix.affected([]string{"notes"}) {
		t.Error("a model with SearchIndexed must sync on every update")
	}
}

var _ scoped[Scoped] = Scoped{}

type Scoped struct{ ID int64 }

func (Scoped) SearchIndexed(q model.Builder[Scoped]) model.Builder[Scoped] { return q }

// like is LIKE with ESCAPE '!'.
func like(pattern, s string) bool {
	if pattern == "" {
		return s == ""
	}
	switch c := pattern[0]; {
	case c == '%':
		return like(pattern[1:], s) || s != "" && like(pattern, s[1:])
	case s == "":
		return false
	case c == '_':
		return like(pattern[1:], s[1:])
	case c == '!':
		return len(pattern) > 1 && pattern[1] == s[0] && like(pattern[2:], s[1:])
	default:
		return c == s[0] && like(pattern[1:], s[1:])
	}
}

// Whatever the terms, the pattern matches them alone.
func FuzzEscape(f *testing.F) {
	f.Add("100%", "now 100% off")
	f.Add("a_b", "axb")
	f.Add("!%", "!!%")
	f.Add("'; DROP", "x")
	f.Fuzz(func(t *testing.T, terms, value string) {
		if len(terms) > 16 || len(value) > 32 {
			t.Skip()
		}
		if got, want := like("%"+escape(terms)+"%", value), strings.Contains(value, terms); got != want {
			t.Errorf("contains %q in %q: %v, want %v", terms, value, got, want)
		}
		if got, want := like(escape(terms)+"%", value), strings.HasPrefix(value, terms); got != want {
			t.Errorf("%q starts with %q: %v, want %v", value, terms, got, want)
		}
	})
}

func FuzzParseTag(f *testing.F) {
	for _, tag := range []string{"text", "text,weight=3", "prefix,filterable", "sortable", "weight=", ",", "weight=99999999999999999999"} {
		f.Add(tag)
	}
	f.Fuzz(func(t *testing.T, tag string) {
		field, err := parseTag(tag, reflect.TypeFor[string](), false)
		if err == nil && (field.Weight < 1 || field.Match == NoMatch && !field.Filter && !field.Sort) {
			t.Errorf("%q = %+v", tag, field)
		}
	})
}
