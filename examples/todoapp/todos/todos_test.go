package todos

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/examples/todoapp/auth"
)

func TestServiceLifecycle(t *testing.T) {
	ctx := t.Context()
	s := &Service{StorePath: filepath.Join(t.TempDir(), "todos.json")}
	ada := auth.User{Name: "ada"}

	created, err := s.Create(ctx, NewTodo{Title: "Milk", User: ada})
	if err != nil || created.ID != 1 || created.Location != "/v1/todos/1" || created.By != "ada" {
		t.Fatalf("Create = %+v %v", created, err)
	}
	if _, err := s.Create(ctx, NewTodo{Title: "Milk", User: ada}); !errors.As(err, new(NameTaken)) {
		t.Fatalf("duplicate = %v, want NameTaken", err)
	}
	if _, err := s.Create(ctx, NewTodo{Title: "paid", User: ada}); !errors.As(err, new(NoCredit)) {
		t.Fatalf("paid = %v, want NoCredit", err)
	}

	reloaded := &Service{StorePath: s.StorePath} // state survives a restart
	if got, err := reloaded.Get(ctx, TodoID{ID: 1}); err != nil || got.Title != "Milk" {
		t.Fatalf("Get after reload = %+v %v", got, err)
	}
	page, _ := reloaded.List(ctx, Search{Query: "il", User: auth.Some(ada)})
	if page.For != "ada" || len(page.Todos) != 1 {
		t.Fatalf("List = %+v", page)
	}
	if anon, _ := reloaded.List(ctx, Search{}); anon.For != "everybody" {
		t.Fatalf("anonymous List = %+v", anon)
	}
	if _, err := reloaded.Delete(ctx, DeleteTodo{ID: 1}); err != nil {
		t.Fatalf("Delete = %v", err)
	}
	if _, err := reloaded.Get(ctx, TodoID{ID: 1}); !errors.As(err, new(TodoNotFound)) {
		t.Fatalf("Get after Delete = %v, want TodoNotFound", err)
	}
}

func TestExportEscapesFormulas(t *testing.T) {
	s := &Service{}
	for _, title := range []string{"=SUM(A1)", "+1", "plain"} {
		if _, err := s.Create(t.Context(), NewTodo{Title: title, User: auth.User{Name: "@bob"}}); err != nil {
			t.Fatal(err)
		}
	}
	out, err := s.Export(t.Context(), struct{}{})
	want := "id,title,by\n1,'=SUM(A1),'@bob\n2,'+1,'@bob\n3,plain,'@bob\n"
	if err != nil || out.Body != want {
		t.Fatalf("Export = %q %v, want %q", out.Body, err, want)
	}
}

func TestInputHooks(t *testing.T) {
	in := &NewTodo{Title: "  Milk \t"}
	if err := in.InTransform(t.Context()); err != nil || in.Title != "Milk" {
		t.Fatalf("InTransform = %q %v", in.Title, err)
	}
	if err := (&WindowInput{Start: 5 * time.Second, End: 5 * time.Second}).Validate(t.Context()); err == nil {
		t.Fatal("an empty window passed Validate")
	}
	if err := (&WindowInput{Start: time.Second, End: 2 * time.Second}).Validate(t.Context()); err != nil {
		t.Fatalf("Validate = %v", err)
	}
	if got := (DeleteTodo{ID: 3}).CLIConfirm(t.Context()); got != "Delete todo #3?" {
		t.Fatalf("CLIConfirm = %q", got)
	}
}

func TestWriteTerminalCSV(t *testing.T) {
	var out strings.Builder
	if err := writeTerminalCSV(&out, "id,title,by\n1,co\x1b[31mlor\u202e,ada\n"); err != nil {
		t.Fatal(err)
	}
	if got, want := out.String(), "id,title,by\n1,color,ada\n"; got != want {
		t.Fatalf("CSV = %q, want %q", got, want)
	}
}
