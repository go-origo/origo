package scaffold

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A generated file that starts a package carries its package comment, so the
// package passes the linters; one added to an existing package does not.
func TestNewPackageGetsComment(t *testing.T) {
	gens := map[string]func(Module) (*Plan, error){
		"command": func(m Module) (*Plan, error) { return NewCommand(m, MakeCommand{Ref: "todos.Archive"}) },
		"event":   func(m Module) (*Plan, error) { return NewEvent(m, MakeEvent{Ref: "todos.Archived"}) },
		"job":     func(m Module) (*Plan, error) { return NewJob(m, MakeJob{Ref: "todos.Purge"}) },
		"middleware": func(m Module) (*Plan, error) {
			return NewMiddleware(m, MakeMiddleware{Ref: "todos.RequireAdmin"})
		},
		"migration": func(m Module) (*Plan, error) {
			return NewMigration(m, MakeMigration{Name: "create_posts_table", Dir: "todos", Now: now})
		},
		"model": func(m Module) (*Plan, error) {
			return NewModel(m, MakeModel{Name: "Post", Dir: "todos", Factory: true, FactoryDir: "factories", Now: now})
		},
	}
	for name, gen := range gens {
		t.Run(name, func(t *testing.T) {
			for _, existing := range []bool{false, true} {
				m := Module{Root: t.TempDir(), Path: "example.com/x"}
				if existing {
					for _, dir := range []string{"todos", "factories"} {
						if err := os.MkdirAll(filepath.Join(m.Root, dir), 0o755); err != nil {
							t.Fatal(err)
						}
						src := "// Package " + dir + " exists.\npackage " + dir + "\n"
						if err := os.WriteFile(filepath.Join(m.Root, dir, "doc.go"), []byte(src), 0o644); err != nil {
							t.Fatal(err)
						}
					}
				}
				p, err := gen(m)
				if err != nil {
					t.Fatal(err)
				}
				for _, f := range p.Files {
					if strings.HasSuffix(f.Path, "_test.go") {
						continue
					}
					pkg := filepath.Base(filepath.Dir(f.Path))
					has := strings.HasPrefix(string(f.Body), "// Package "+pkg+" ")
					if has == existing {
						t.Errorf("existing package %v: %s has package comment %v:\n%s", existing, f.Path, has, f.Body)
					}
				}
			}
		})
	}
}
