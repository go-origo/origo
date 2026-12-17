package scaffold

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNewTestRejects(t *testing.T) {
	root := t.TempDir()
	m := Module{Root: root, Path: "example.com/x"}
	src := `package todos

import (
	"context"
	"time"

	"github.com/go-origo/origo/core"
)

type in struct{}

type Item struct{}

func Hidden(context.Context, in) (Item, core.NoErrors) { return Item{}, nil }

func Wrong(context.Context) error { return nil }

func Watch(_ context.Context, _ core.NoInput, _ *core.Stream[Item]) core.NoErrors { return nil }

func Since(_ context.Context, _ map[string]time.Duration) ([]*Item, core.NoErrors) { return nil, nil }

func TestDone(t any) {}

func Done(context.Context, Item) (Item, core.NoErrors) { return Item{}, nil }
`
	if err := os.MkdirAll(filepath.Join(root, "todos"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "todos", "todos.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		mt   MakeTest
		want string
	}{
		{MakeTest{Ref: "todos.Missing"}, "declares no func Missing"},
		{MakeTest{Ref: "todos.Hidden"}, "unexported"},
		{MakeTest{Ref: "todos.Wrong"}, "want func(context.Context, In)"},
		{MakeTest{Ref: "todos.Done"}, "already declares TestDone"},
		{MakeTest{Ref: "posts.Create"}, "holds no package"},
		{MakeTest{Ref: "todos.Watch", Channels: []string{"ws"}}, `--channels: unknown "ws"`},
	} {
		if _, err := NewTest(m, c.mt); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v, want %q", c.mt, err, c.want)
		}
	}

	p, err := NewTest(m, MakeTest{Ref: "todos.Watch", Channels: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	body := string(p.Files[0].Body)
	for _, want := range []string{"*core.StreamCommand[core.NoInput, todos.Item]", "cmd = a.\n", "Doc(core.Doc{Summary: \"Watch\"})", "Stream(todos.Watch)", "origotest.StreamParity(t, c, cmd, in)"} {
		if !strings.Contains(body, want) {
			t.Errorf("stream test lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "web") || strings.Contains(body, "cli") {
		t.Errorf("Call-only test configures a channel:\n%s", body)
	}

	p, err = NewTest(m, MakeTest{Ref: "todos.Since"})
	if err != nil {
		t.Fatal(err)
	}
	body = string(p.Files[0].Body)
	for _, want := range []string{`"time"`, "*core.Command[map[string]time.Duration, []*todos.Item]", `HTTP("POST /todos/since").CLI("todos since").MCP("todos_since")`} {
		if !strings.Contains(body, want) {
			t.Errorf("test lacks %q:\n%s", want, body)
		}
	}
	if p.Files[0].Path != "todos/since_test.go" || !strings.Contains(p.Next, "go test ./todos -run TestSince") {
		t.Errorf("%s\n%s", p.Files[0].Path, p.Next)
	}
	// A test file of that name already there: Write refuses it.
	if err := os.WriteFile(filepath.Join(root, "todos", "since_test.go"), []byte("package todos\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := p.Write(root); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("Write over a test: %v", err)
	}
}
