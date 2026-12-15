package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-origo/origo/internal/check"
)

const modelApp = `package main

import (
	"time"

	"github.com/go-origo/origo/database/model"
)

type Post struct {
	ID        int64
	UserID    int64
	Title     string
	Body      *string
	CreatedAt time.Time
	User      *User ` + "`model:\"belongs_to\"`" + `
}

type User struct {
	ID    int64
	Posts []Post ` + "`model:\"has_many\"`" + `
}

var _ = model.Of[Post]

func main() {}
`

func runModelShow(t *testing.T, dir string, args ...string) (int, string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code := run(context.Background(), append([]string{"-C", dir, "model:show"}, args...), env{
		stdin: strings.NewReader(""), stdout: &out, stderr: &errOut,
		build: func(context.Context, string, string, io.Writer) (string, func(), error) {
			t.Fatal("model:show built the app")
			return "", nil, nil
		},
	})
	return code, out.String(), errOut.String()
}

func TestModelShow(t *testing.T) {
	if testing.Short() {
		t.Skip("type-checks a module")
	}
	dir := checkModule(t, modelApp)

	code, out, errOut := runModelShow(t, dir, "Post")
	for _, want := range []string{
		"main.Post  main.go:9\ntable  posts\n",
		"id          ID         int64      primary, generated\n",
		"body        Body       string     nullable\n",
		"created_at  CreatedAt  time.Time  created_at\n",
		"user      belongs_to  main.User  user_id -> id\n",
	} {
		if code != 0 || !strings.Contains(out, want) {
			t.Fatalf("model:show Post = %d, want %q in:\n%s%s", code, want, out, errOut)
		}
	}
	if code, out, _ := runModelShow(t, dir, "main.User"); code != 0 || !strings.Contains(out, "posts     has_many  main.Post  id <- user_id\n") {
		t.Fatalf("model:show main.User = %d:\n%s", code, out)
	}

	code, out, _ = runModelShow(t, dir)
	if code != 0 || !strings.Contains(out, "MODEL      TABLE  COLUMNS  RELATIONS  AT\nmain.Post  posts  5        1          main.go:9\nmain.User  users  1        1") {
		t.Fatalf("model:show = %d:\n%s", code, out)
	}

	code, out, _ = runModelShow(t, dir, "--json", "Post")
	var m check.Model
	if err := json.Unmarshal([]byte(out), &m); err != nil || code != 0 || m.Table != "posts" || len(m.Columns) != 5 {
		t.Fatalf("--json = %d %v:\n%s", code, err, out)
	}

	if code, _, errOut := runModelShow(t, dir, "Pots"); code != 2 || !strings.Contains(errOut, "no model Pots in ./... (did you mean Post?)") {
		t.Fatalf("unknown model = %d %s", code, errOut)
	}
	if err := os.WriteFile(filepath.Join(dir, "broken.go"), []byte("package main\n\nfunc broken() { undefined() }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := runModelShow(t, dir, "Post"); code != 2 || !strings.Contains(errOut, "undefined") {
		t.Fatalf("broken package = %d %s", code, errOut)
	}
}
