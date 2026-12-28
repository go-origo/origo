package check

import (
	"context"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/internal/dbmeta"
)

const dbFixture = `package app

import (
	"context"
	"strings"
	"time"

	d "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/model"
)

type User struct {
	ID    int64
	Name  string
	Posts []Post ` + "`model:\"has_many\"`" + `
}

type Post struct {
	ID        int64
	UserID    int64
	Title     string
	Votes     int64
	Secret    string ` + "`db:\"-\"`" + `
	Headline  string ` + "`db:\"head_line\"`" + `
	CreatedAt time.Time
	User      *User ` + "`model:\"belongs_to\"`" + `
}

type Alias = Post

type Odd struct {
	ID int64
	X  map[string]int
}

const c = "ti" + "tel"

func scope(q model.Builder[Post]) model.Builder[Post] { return q.Where(d.Eq("votes", 1)) }

func use(ctx context.Context, sortKey string) {
	q := model.Query[Post]()
	_, _ = q.Where(d.Eq("titel", "title")).Get(ctx)
	_, _ = q.OrderBy(c).Get(ctx)
	_, _ = q.Where(d.Or(d.Eq("title", "titel"), d.GT("votes", 1))).Get(ctx)
	_, _ = q.Where(d.Eq(sortKey, 1)).Get(ctx)
	_, _ = (q).Where(d.Not(d.In("secret", 1, 2))).Get(ctx)
	_, _ = q.Where(d.Eq("head_line", d.Col("headline"))).Get(ctx)
	_, _ = model.Query[Alias]().Latest("created_at").Get(ctx)
	_, _ = scope(model.Query[Post]()).OrderByDesc("vote").Get(ctx)
	_, _ = q.Where(d.Eq("posts.title", 1), d.Eq("users.id", 2), d.Eq("bad name", 3)).Get(ctx)
	_, _ = model.Query[Odd]().Where(d.Eq("nope", 1)).Get(ctx)
	_ = d.Table("posts").Select("anything").Where(d.Eq("whatever", 1))
	q.Where(d.Eq("title", "x"))
	_ = strings.ToLower(c)
	_, _ = q.With("user.posts", "usr").Get(ctx)
	_, _ = q.WhereHas("user", d.Eq("nam", 1)).Get(ctx)
	_, _ = model.Query[User]().WithCount("post").Get(ctx)
	q.With("user")
	_, _ = q.Where(d.Eq("id", 1)).Increment(ctx, "vots", 1)
	_, _ = q.Where(d.Eq("id", 1)).Update(ctx, d.Values{"titl": "x", "votes": 1})
	_, _ = q.With("user.posts.user").Has("user.post").Get(ctx)
	_ = model.Load(ctx, &Post{}, "usr")
	_ = model.LoadMany(ctx, []User{}, "posts.usr")
	_ = model.Increment(ctx, &Post{}, "vots", 1)
	_ = model.Update(ctx, &Post{}, d.Values{"titl": "x"})
	_ = model.Upsert(ctx, &Post{}, d.Conflict("titel"))
	_ = model.Associate(&Post{}, "usr", &User{})
	_, _ = model.Query[User]().WithCount("posts").Get(ctx)
	_, _ = model.Query[User]().WithQuery("posts", model.Query[User]()).Get(ctx)
	_, _ = q.Where(d.InQuery("titel", d.Table("t").Select("x"))).Get(ctx)
	_, _ = model.Query[Hooky]().Get(ctx)
	_, _ = model.Query[Hooky]().Get(ctx)
	_ = model.Load(ctx, &Post{}, "user")
	_, _, _ = d.Table("posts").WhereRaw(d.Raw("votes > ? AND "+c+" IS NOT NULL", 1)).ToSQL()
	_, _, _ = d.Table("posts").WhereRaw(d.Raw("votes > " + sortKey)).ToSQL()
	_, _, _ = d.Table("posts").OrderByRaw(d.Raw(sortKey)).ToSQL() //origo:ignore raw
}

type Hooky struct{ ID int64 }

func (h *Hooky) BeforeCreate() error { return nil }
`

func TestDBFindings(t *testing.T) {
	t.Parallel()
	dir := setupTempModule(t, map[string]string{"app/app.go": dbFixture})
	diags, err := Analyze(context.Background(), dir, "./...")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, d := range diags {
		got = append(got, d.String())
	}
	want := []string{
		`app/app.go:42: Post has no column "titel" (did you mean "title"?)`,
		`app/app.go:43: Post has no column "titel" (did you mean "title"?)`,
		`app/app.go:46: Post has no column "secret"`,
		`app/app.go:47: Post has no column "headline" (did you mean "head_line"?)`,
		`app/app.go:49: Post has no column "vote" (did you mean "votes"?)`,
		`app/app.go:50: Post query cannot use column "users.id" of another table`,
		`app/app.go:50: invalid column name "bad name"`,
		`app/app.go:51: Odd.X: unsupported field type; use db:",json" or db:"-"`,
		`app/app.go:53: discarded model.Builder[Post].Where result`,
		`app/app.go:55: Post has no relationship "usr" (did you mean "user"?)`,
		`app/app.go:56: User has no column "nam" (did you mean "name"?)`,
		`app/app.go:57: User has no relationship "post" (did you mean "posts"?)`,
		`app/app.go:58: discarded model.Builder[Post].With result`,
		`app/app.go:59: Post has no column "vots" (did you mean "votes"?)`,
		`app/app.go:60: Post has no column "titl" (did you mean "title"?)`,
		`app/app.go:61: User has no relationship "post" (did you mean "posts"?)`,
		`app/app.go:62: Post has no relationship "usr" (did you mean "user"?)`,
		`app/app.go:63: Post has no relationship "usr" (did you mean "user"?)`,
		`app/app.go:64: Post has no column "vots" (did you mean "votes"?)`,
		`app/app.go:65: Post has no column "titl" (did you mean "title"?)`,
		`app/app.go:66: Post has no column "titel" (did you mean "title"?)`,
		`app/app.go:67: Post has no relationship "usr" (did you mean "user"?)`,
		`app/app.go:68: User has no field tagged model:"count=posts" for WithCount`,
		`app/app.go:69: WithQuery takes a model.Builder[Post], not model.Builder[User]`,
		`app/app.go:70: Post has no column "titel" (did you mean "title"?)`,
		`app/app.go:71: Hooky.BeforeCreate: a BeforeCreate hook must be func(context.Context) error on the pointer receiver`,
		`app/app.go:75: db.Raw SQL is not a constant: pass values as ? arguments (opt out with //origo:ignore raw)`,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("diagnostics:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// TestDBEncryptedJSONColumn uses a type with the methods of hash.Encrypted, which
// is in a module of its own.
func TestDBEncryptedJSONColumn(t *testing.T) {
	t.Parallel()
	dir := setupTempModule(t, map[string]string{"app/app.go": `package app

import (
	"context"

	"github.com/go-origo/origo/database/model"
)

type Sealed[T any] struct{ Value T }

func (Sealed[T]) EncryptColumn(context.Context) (string, error)  { return "", nil }
func (*Sealed[T]) DecryptColumn(context.Context, string) error   { return nil }
func (*Sealed[T]) Scan(any) error                                { return nil }

type Account struct {
	ID    int64
	Token Sealed[string]
	Codes *Sealed[[]string] ` + "`db:\",json\"`" + `
}

func use(ctx context.Context) {
	_, _ = model.Query[Account]().Get(ctx)
}
`})
	diags, err := Analyze(context.Background(), dir, "./...")
	if err != nil {
		t.Fatal(err)
	}
	want := "app/app.go:22: Account.Codes: an encrypted column is never a json column: remove the json option"
	if len(diags) != 1 || diags[0].String() != want {
		t.Fatalf("diagnostics = %v, want %s", diags, want)
	}
}

type parityPost struct {
	ID        int64
	UserID    int64
	Title     string `db:"head_line"`
	Skip      string `db:"-"`
	HTTPCode  int
	Note      *string
	Meta      struct{ Votes int64 } `db:",embed"`
	When      time.Time
	CreatedAt *time.Time
	secret    string
}

// TestDBParityWithRuntime compiles the same struct through go/types and
// through the reflect adapter's rules and expects the same columns.
func TestDBParityWithRuntime(t *testing.T) {
	t.Parallel()
	src := `package app

import "time"

type parityPost struct {
	ID        int64
	UserID    int64
	Title     string ` + "`db:\"head_line\"`" + `
	Skip      string ` + "`db:\"-\"`" + `
	HTTPCode  int
	Note      *string
	Meta      struct{ Votes int64 } ` + "`db:\",embed\"`" + `
	When      time.Time
	CreatedAt *time.Time
	secret    string
}

var _ = parityPost{}.secret
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "app.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := (&types.Config{Importer: importer.ForCompiler(fset, "source", nil)}).Check("app", fset, []*ast.File{f}, nil)
	if err != nil {
		t.Fatal(err)
	}
	s, _, ok := structOfNamed(pkg.Scope().Lookup("parityPost").Type().(*types.Named))
	if !ok {
		t.Fatal("not a struct")
	}
	m, errs := dbmeta.Compile(s)
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	var cols []string
	for _, c := range m.Columns {
		cols = append(cols, c.Name+":"+c.Type)
	}
	want := []string{"id:int64", "user_id:int64", "head_line:string", "http_code:int", "note:string", "votes:int64", "when:time.Time", "created_at:time.Time"}
	if !slices.Equal(cols, want) {
		t.Fatalf("go/types columns = %v", cols)
	}
	// The runtime adapter names types with reflect; they must agree.
	rt := reflect.TypeFor[parityPost]()
	for i, name := range []string{"ID", "UserID", "Title", "HTTPCode"} {
		f, _ := rt.FieldByName(name)
		if got := strings.SplitN(want[[]int{0, 1, 2, 3}[i]], ":", 2)[1]; f.Type.String() != got {
			t.Fatalf("%s: reflect %s, go/types %s", name, f.Type, got)
		}
	}
	_ = parityPost{}.secret
}
