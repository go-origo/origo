package dbmeta

import (
	"strings"
	"testing"
)

func TestNaming(t *testing.T) {
	for in, want := range map[string]string{
		"UserID": "user_id", "HTTPServerID": "http_server_id", "GitHubToken": "git_hub_token",
		"ID": "id", "Title": "title", "Field2": "field2", "CreatedAt": "created_at",
	} {
		if got := Snake(in); got != want {
			t.Errorf("Snake(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{
		"Post": "posts", "BlogPost": "blog_posts", "Category": "categories", "Box": "boxes",
		"Address": "addresses", "Day": "days", "Match": "matches", "Wish": "wishes",
	} {
		if got := TableName(in); got != want {
			t.Errorf("TableName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestValidIdent(t *testing.T) {
	for _, s := range []string{"a", "_x", "Post_2", strings.Repeat("a", 63)} {
		if !ValidIdent(s) {
			t.Errorf("ValidIdent(%q) = false", s)
		}
	}
	for _, s := range []string{"", "2a", "a b", "a.b", `a"`, "a;", "a-b", "*", "é", "a\x00", strings.Repeat("a", 64), "a/*"} {
		if ValidIdent(s) {
			t.Errorf("ValidIdent(%q) = true", s)
		}
	}
}

func TestSuggest(t *testing.T) {
	if got := Suggest("titel", []string{"id", "title", "votes"}); got != "title" {
		t.Errorf("Suggest = %q", got)
	}
	if got := Suggest("zzzzzz", []string{"id", "title"}); got != "" {
		t.Errorf("Suggest = %q, want none", got)
	}
}

func scalar(name string, idx int, typ string) Field {
	return Field{Name: name, Index: idx, Exported: true, Kind: Scalar, Type: typ, SignedInt: typ == "int64"}
}

func TestCompile(t *testing.T) {
	s := &Struct{Name: "BlogPost", Key: "p.BlogPost", Fields: []Field{
		scalar("ID", 0, "int64"),
		scalar("UserID", 1, "int64"),
		{Name: "Title", Index: 2, Exported: true, Kind: Scalar, Type: "string", DB: "headline", HasDB: true},
		{Name: "Meta", Index: 3, Exported: true, Kind: StructValue, DB: ",embed", HasDB: true, Elem: &Struct{Fields: []Field{scalar("Votes", 0, "int64")}}},
		{Name: "CreatedAt", Index: 4, Exported: true, Kind: Scalar, Type: "time.Time", Time: true},
		{Name: "secret", Index: 5, Kind: Scalar},
		{Name: "Skip", Index: 6, Exported: true, Kind: Other, DB: "-", HasDB: true},
		{Name: "User", Index: 7, Exported: true, Kind: StructPtr, Model: "belongs_to", HasModel: true, Target: "p.User", TargetName: "User"},
	}}
	m, errs := Compile(s)
	if len(errs) > 0 || len(m.CheckModel()) > 0 {
		t.Fatal(errs, m.CheckModel())
	}
	if m.Table != "blog_posts" || strings.Join(m.Names(), ",") != "id,user_id,headline,votes,created_at" {
		t.Fatalf("table %q columns %v", m.Table, m.Names())
	}
	if !m.Columns[0].PK || !m.Columns[0].AutoID || m.Columns[4].Role != RoleCreatedAt || m.Columns[3].Field != "Meta.Votes" || len(m.Columns[3].Path) != 2 {
		t.Fatalf("columns %+v", m.Columns)
	}
	user, _ := Compile(&Struct{Name: "User", Key: "p.User", Fields: []Field{scalar("ID", 0, "int64")}})
	if errs := m.BindEdges(func(string) (*Model, error) { return user, nil }); len(errs) > 0 {
		t.Fatal(errs)
	}
	if e := m.Edges[0]; e.ForeignKey != "user_id" || e.OwnerKey != "id" || e.Name != "user" {
		t.Fatalf("edge %+v", e)
	}
}

func TestCompileErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		fields []Field
		want   string
	}{
		"duplicate":    {[]Field{scalar("ID", 0, "int64"), {Name: "Other", Index: 1, Exported: true, Kind: Scalar, DB: "id", HasDB: true}}, `duplicate column "id"`},
		"unknown opt":  {[]Field{{Name: "A", Exported: true, Kind: Scalar, DB: ",nope", HasDB: true}}, "unknown db tag option"},
		"repeat opt":   {[]Field{{Name: "A", Exported: true, Kind: Scalar, DB: ",json,json", HasDB: true}}, "repeated"},
		"pk json":      {[]Field{{Name: "A", Exported: true, Kind: Scalar, DB: ",pk,json", HasDB: true}}, "primary key cannot be a json"},
		"two pk":       {[]Field{{Name: "A", Exported: true, Kind: Scalar, DB: ",pk", HasDB: true}, {Name: "B", Index: 1, Exported: true, Kind: Scalar, DB: ",pk", HasDB: true}}, "more than one"},
		"unexported":   {[]Field{{Name: "a", Kind: Scalar, DB: "a", HasDB: true}}, "unexported"},
		"map":          {[]Field{{Name: "A", Exported: true, Kind: Other}}, "unsupported field type"},
		"bad name":     {[]Field{{Name: "A", Exported: true, Kind: Scalar, DB: "a b", HasDB: true}}, "invalid column name"},
		"both tags":    {[]Field{{Name: "A", Exported: true, Kind: StructPtr, DB: "a", HasDB: true, Model: "belongs_to", HasModel: true}}, "not both"},
		"rel shape":    {[]Field{{Name: "A", Exported: true, Kind: StructPtr, Model: "has_many", HasModel: true}}, "slice of structs"},
		"rel option":   {[]Field{{Name: "A", Exported: true, Kind: StructPtr, Model: "belongs_to,local_key=x", HasModel: true}}, "does not apply"},
		"count type":   {[]Field{{Name: "A", Exported: true, Kind: Scalar, Model: "count=posts", HasModel: true}}, "signed integer"},
		"count rel":    {[]Field{{Name: "A", Exported: true, Kind: Scalar, SignedInt: true, Model: "count=posts", HasModel: true}}, "names no relationship"},
		"count option": {[]Field{{Name: "A", Exported: true, Kind: Scalar, SignedInt: true, Model: "count=posts,x", HasModel: true}}, "no other option"},
		"soft twice": {[]Field{
			{Name: "A", Exported: true, Kind: Scalar, SoftDelete: true},
			{Name: "B", Exported: true, Kind: Scalar, SoftDelete: true, DB: "b", HasDB: true},
		}, "more than one model.DeletedAt"},
		"soft json":     {[]Field{{Name: "A", Exported: true, Kind: Scalar, SoftDelete: true, DB: ",json", HasDB: true}}, "plain top-level"},
		"created type":  {[]Field{{Name: "CreatedAt", Exported: true, Kind: Scalar, Type: "string"}}, "must be a time.Time"},
		"embedded anon": {[]Field{{Name: "Base", Exported: true, Anonymous: true, Kind: StructValue, Elem: &Struct{}}}, "embedded struct needs"},
	} {
		t.Run(name, func(t *testing.T) {
			_, errs := Compile(&Struct{Name: "T", Fields: tc.fields})
			if len(errs) == 0 || !strings.Contains(errs[0].Error(), tc.want) {
				t.Fatalf("errs = %v, want %q", errs, tc.want)
			}
		})
	}
}

func TestBindEdgesMissingKey(t *testing.T) {
	post, _ := Compile(&Struct{Name: "Post", Key: "Post", Fields: []Field{scalar("ID", 0, "int64"),
		{Name: "User", Index: 1, Exported: true, Kind: StructPtr, Model: "belongs_to", HasModel: true, Target: "User", TargetName: "User"}}})
	user, _ := Compile(&Struct{Name: "User", Key: "User", Fields: []Field{scalar("ID", 0, "int64")}})
	errs := post.BindEdges(func(string) (*Model, error) { return user, nil })
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), `Post.User: Post has no column "user_id"`) {
		t.Fatalf("errs = %v", errs)
	}
}
