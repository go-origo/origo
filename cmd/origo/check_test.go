package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/go-origo/origo/internal/check"
)

func checkModule(t *testing.T, mainGo string) string {
	t.Helper()
	// A module of its own, outside any workspace the tests run in.
	t.Setenv("GOWORK", "off")
	dir := t.TempDir()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	goMod := fmt.Sprintf("module example.com/testapp\n\ngo 1.27\n\nrequire github.com/go-origo/origo v0.0.0\n\nreplace github.com/go-origo/origo => %s\n", strconv.Quote(root))
	for name, body := range map[string]string{"go.mod": goMod, "main.go": mainGo} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

const dirtyApp = `package main

import (
	"context"
	"fmt"

	"github.com/go-origo/origo/core"
)

func Orphan(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
	return core.NoOutput{}, nil
}

func main() {
	fmt.Printf("%d\n", "s")
}
`

const cleanApp = `package main

import (
	"context"

	"github.com/go-origo/origo/core"
)

func Ping(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
	return core.NoOutput{}, nil
}

func main() {
	app := new(core.App)
	app.HTTP("GET /ping").Command(Ping)
}
`

func runCheck(t *testing.T, dir string, args ...string) (int, string, string) {
	t.Helper()
	t.Setenv("ORIGO_FAKE_APP", "1")
	var out, errOut bytes.Buffer
	code := run(context.Background(), append([]string{"-C", dir, "check"}, args...), env{
		stdin: strings.NewReader(""), stdout: &out, stderr: &errOut,
		build: func(context.Context, string, string, io.Writer) (string, func(), error) {
			return os.Args[0], nil, nil
		},
		start: runChild,
	})
	return code, out.String(), errOut.String()
}

func TestCheck(t *testing.T) {
	if testing.Short() {
		t.Skip("type-checks a module")
	}
	dirty := checkModule(t, dirtyApp)
	code, out, errOut := runCheck(t, dirty)
	if code != 1 ||
		!strings.Contains(out, "main.go:10:6: error unregistered-command: unregistered origo command Orphan\n") ||
		!strings.Contains(out, "main.go:15:") || !strings.Contains(out, "error vet: ") {
		t.Fatalf("exit %d:\n%s%s", code, out, errOut)
	}

	code, out, _ = runCheck(t, dirty, "--json", "--tag=vet")
	var r checkReport
	if err := json.Unmarshal([]byte(out), &r); err != nil || code != 1 || r.OK || len(r.Diagnostics) != 1 || r.Diagnostics[0].Code != check.CodeVet {
		t.Fatalf("--json --tag=vet: exit %d, %v: %s", code, err, out)
	}
	if code, out, _ = runCheck(t, dirty, "--no-vet", "--code=unregistered-command"); code != 1 || strings.Count(out, "\n") != 1 {
		t.Fatalf("--code: exit %d:\n%s", code, out)
	}
	if code, out, _ = runCheck(t, dirty, "--tag=db"); code != 0 || out != "" {
		t.Fatalf("no db findings: exit %d:\n%s", code, out)
	}

	clean := checkModule(t, cleanApp)
	if code, out, errOut = runCheck(t, clean); code != 0 || out != "" {
		t.Fatalf("clean: exit %d:\n%s%s", code, out, errOut)
	}

	// The fake app's manifest has an MCP tool without a description: a warning.
	code, out, errOut = runCheck(t, clean, "--app", "--no-vet")
	if code != 0 || !strings.Contains(out, "routes.go:7: warning mcp-description: ") {
		t.Fatalf("--app: exit %d:\n%s%s", code, out, errOut)
	}
	if code, _, _ = runCheck(t, clean, "--app", "--no-vet", "--strict"); code != 1 {
		t.Fatalf("--app --strict: exit %d, want 1", code)
	}
	if code, out, _ = runCheck(t, clean, "--app", "--no-vet", "--tag=http"); code != 0 || strings.Contains(out, "mcp-description") || !strings.Contains(out, "http-summary") {
		t.Fatalf("--tag=http: exit %d:\n%s", code, out)
	}
	if code, _, _ = runCheck(t, clean, "--bogus"); code != 2 {
		t.Fatalf("bad flag: exit %d, want 2", code)
	}
	if code, out, _ = runCheck(t, filepath.Join(clean, "missing")); code != 2 {
		t.Fatalf("missing dir: exit %d, want 2:\n%s", code, out)
	}
}

func TestCheckDeploy(t *testing.T) {
	dir := checkModule(t, "package main\n\nfunc main() {}\n")
	r := runFake(t, "", nil, "-C", dir, "check", "--no-vet", "--deploy")
	if r.code != 1 || !strings.Contains(r.stdout, "error deploy-config: API_SECRET is missing") {
		t.Fatalf("%+v", r)
	}
	r = runFake(t, "", nil, "-C", dir, "check", "--no-vet", "--deploy", "--env-file", "prod.env")
	if r.code != 0 || !strings.Contains(r.stdout, "warning deploy-docs") {
		t.Fatalf("--env-file: %+v", r)
	}
	r = runFake(t, "", nil, "-C", dir, "check", "--no-vet", "--deploy", "--env-file", "prod.env", "--strict", "--json")
	if r.code != 1 || !strings.Contains(r.stdout, `"tags":["deploy"]`) {
		t.Fatalf("--strict --json: %+v", r)
	}
	r = runFake(t, "", nil, "-C", dir, "check", "--no-vet", "--deploy", "--env-file", "ready.env", "--strict")
	if r.code != 0 || !strings.Contains(r.stdout, "info deploy-uses: mail: postmark") {
		t.Fatalf("info with --strict: %+v", r)
	}
	r = runFake(t, "", nil, "-C", dir, "check", "--no-vet", "--deploy", "--env-file", "ready.env", "--strict", "--json")
	if r.code != 0 || !strings.Contains(r.stdout, `"ok":true`) || !strings.Contains(r.stdout, `"severity":"info"`) {
		t.Fatalf("info with --strict --json: %+v", r)
	}
}
