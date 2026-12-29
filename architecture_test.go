package origo_test

import (
	"os/exec"
	"slices"
	"strings"
	"testing"
)

const module = "github.com/go-origo/origo"

// allowedImports mirrors the dependency rules in AGENTS.md. Every package must
// be listed, so a new package needs an explicit decision about its boundary.
var allowedImports = map[string][]string{
	"":                          {"cli", "core", "cron", "internal/boot", "internal/channel", "internal/drivers", "internal/manifest", "internal/observe", "internal/runlock", "internal/term", "mcp", "web", "ws"},
	"bench/runner":              {},
	"bench/stress":              {"core", "internal/boot", "internal/channel", "mcp", "web"},
	"cli":                       {"core", "internal/channel", "internal/term"},
	"core":                      {"internal/channel", "internal/commit", "internal/observe", "openapi"},
	"database":                  {"", "core", "database/internal/plan", "internal/channel", "internal/commit", "internal/drivers"},
	"database/dbtest":           {"", "core", "database", "database/factory"},
	"database/factory":          {"database", "database/model"},
	"database/internal/dbsuite": {"", "core", "database", "database/dbtest", "database/factory", "database/model", "database/schema", "internal/observe", "internal/observetest"},
	"database/internal/plan":    {"internal/channel", "internal/dbmeta", "internal/observe"},
	"database/model":            {"core", "database", "database/internal/plan", "internal/dbmeta"},
	"database/schema":           {"database", "database/internal/plan", "internal/dbmeta"},
	"cron":                      {"core", "internal/channel", "internal/runlock"},
	"internal/boot":             {"core", "internal/channel"},
	"internal/channel":          {},
	"internal/check":            {"internal/dbmeta", "internal/manifest"},
	"internal/commit":           {},
	"internal/dbmeta":           {},
	"internal/drivers":          {},
	"internal/job":              {"core", "internal/channel"},
	"internal/manifest":         {"core", "internal/channel", "internal/term"},
	"internal/observe":          {},
	"internal/observetest":      {"internal/observe"},
	"internal/runlock":          {},
	"internal/safehttp":         {},
	"internal/scaffold":         {"internal/dbmeta"},
	"internal/term":             {},
	"internal/tsclient":         {"internal/channel", "internal/manifest"},
	"mcp":                       {"core", "internal/channel"},
	"openapi":                   {},
	"testing":                   {"", "cli", "core", "internal/channel", "mcp", "web"},
	"web":                       {"core", "internal/channel", "internal/observe", "internal/term", "openapi"},
	"web/middleware":            {"core", "internal/channel"},
	"ws":                        {"core", "internal/channel", "internal/commit"},
}

// TestPackageBoundaries fails when a package imports a module package outside
// its allowlist or any non-stdlib package. Test-only imports are not checked.
func TestPackageBoundaries(t *testing.T) {
	out, err := exec.Command("go", "list", "-f", "{{.ImportPath}} {{join .Imports \" \"}}", "./...").Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	rel := func(p string) (string, bool) {
		if p == module {
			return "", true
		}
		r, ok := strings.CutPrefix(p, module+"/")
		return r, ok
	}
	for line := range strings.Lines(string(out)) {
		fields := strings.Fields(line)
		pkg, _ := rel(fields[0])
		allowed, known := allowedImports[pkg]
		if !known {
			t.Errorf("%s: package missing from allowedImports in architecture_test.go", fields[0])
			continue
		}
		for _, imp := range fields[1:] {
			if r, ok := rel(imp); ok {
				if !slices.Contains(allowed, r) {
					t.Errorf("%s imports %s, which AGENTS.md does not allow", fields[0], imp)
				}
			} else if first, _, _ := strings.Cut(imp, "/"); strings.Contains(first, ".") {
				t.Errorf("%s imports non-stdlib %s; the root module must stay dependency-free", fields[0], imp)
			}
		}
	}
}
