package check

import (
	"context"
	"slices"
	"strings"
	"testing"
)

const modelsFixture = `package models

import (
	"context"
	"time"

	"github.com/go-origo/origo/database/model"
)

type User struct {
	ID        int64
	Email     string
	Bio       *string
	Posts     []Post ` + "`model:\"has_many\"`" + `
	PostCount int    ` + "`model:\"count=posts\"`" + `
	CreatedAt time.Time
	UpdatedAt time.Time
}

type Post struct {
	ID        int64
	UserID    int64
	Title     string
	Meta      map[string]string ` + "`db:\",json\"`" + `
	User      *User ` + "`model:\"belongs_to\"`" + `
	Tags      []Tag ` + "`model:\"belongs_to_many\"`" + `
	DeletedAt model.DeletedAt
}

func (p *Post) BeforeCreate(context.Context) error { return nil }

type Tag struct {
	ID   int64
	Name string ` + "`db:\"label\"`" + `
}

type Named struct{ ID int64 }

func (Named) TableName() string { return "custom" }

type Broken struct {
	ID int64
	X  map[string]int ` + "`db:\"x\"`" + `
}

type Plain struct{ A int }

type unexported struct{ ID int64 }

var _ = model.Of[Named]
`

func TestModels(t *testing.T) {
	t.Parallel()
	dir := setupTempModule(t, map[string]string{"models/models.go": modelsFixture, "seed/seed.go": `package seed

import (
	"github.com/go-origo/origo/database/model"

	"example.com/testapp/models"
)

var _ = model.Query[models.Post]
var _ = model.Of[models.User]
`, "posts/posts.go": `package posts

import "github.com/go-origo/origo/core"

// patch is what model.Patch writes, not a model.
type patch struct {
	Title core.Sometimes[string] ` + "`db:\"title\"`" + `
}

var _ = patch{}
`})
	ms, err := Models(context.Background(), dir, "./...")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, m := range ms {
		names = append(names, m.Name)
	}
	if want := []string{"models.Broken", "models.Named", "models.Plain", "models.Post", "models.Tag", "models.User"}; !slices.Equal(names, want) {
		t.Fatalf("models = %v, want %v", names, want)
	}
	by := func(name string) Model { return ms[slices.IndexFunc(ms, func(m Model) bool { return m.Name == name })] }

	post := by("models.Post")
	if post.Table != "posts" || post.File != "models/models.go" || post.Line != 20 || len(post.Errors) > 0 {
		t.Fatalf("Post = %+v", post)
	}
	cols := map[string]ModelColumn{}
	for _, c := range post.Columns {
		cols[c.Name] = c
	}
	if cols["id"].Key != "primary, generated" || !cols["meta"].JSON || cols["deleted_at"].Role != "deleted_at" {
		t.Errorf("Post columns = %+v", post.Columns)
	}
	if !slices.Equal(post.Hooks, []string{"BeforeCreate"}) {
		t.Errorf("Post hooks = %v", post.Hooks)
	}
	rels := map[string]ModelRelation{}
	for _, r := range post.Relations {
		rels[r.Name] = r
	}
	if r := rels["user"]; r.Kind != "belongs_to" || r.Model != "models.User" || r.ForeignKey != "user_id" || r.OwnerKey != "id" {
		t.Errorf("user = %+v", r)
	}
	if r := rels["tags"]; r.Kind != "belongs_to_many" || r.Pivot == "" || r.PivotKeys == "" {
		t.Errorf("tags = %+v", r)
	}

	user := by("models.User")
	if r := user.Relations[0]; r.Kind != "has_many" || r.ForeignKey != "user_id" || r.LocalKey != "id" {
		t.Errorf("posts = %+v", r)
	}
	if len(user.Counts) != 1 || user.Counts[0] != (ModelCount{"PostCount", "posts"}) {
		t.Errorf("counts = %+v", user.Counts)
	}
	if c := user.Columns[slices.IndexFunc(user.Columns, func(c ModelColumn) bool { return c.Name == "bio" })]; !c.Nullable {
		t.Errorf("bio = %+v", c)
	}
	if by("models.Tag").Columns[1].Name != "label" {
		t.Errorf("Tag = %+v", by("models.Tag").Columns)
	}
	if by("models.Named").Table != "" {
		t.Errorf("Named table = %q, want unknown", by("models.Named").Table)
	}
	if b := by("models.Broken"); len(b.Errors) == 0 || !strings.Contains(b.Errors[0], "X") {
		t.Errorf("Broken = %+v", b)
	}

	for _, tc := range []struct {
		ref, want, suggest string
	}{
		{"Post", "models.Post", ""},
		{"models.Post", "models.Post", ""},
		{"example.com/testapp/models.Post", "models.Post", ""},
		{"Pots", "", "Post"},
	} {
		got, s := FindModel(ms, tc.ref)
		if (tc.want == "") != (len(got) == 0) || len(got) > 0 && got[0].Name != tc.want || s != tc.suggest {
			t.Errorf("FindModel(%q) = %v, %q", tc.ref, got, s)
		}
	}
}
