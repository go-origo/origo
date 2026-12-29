package scaffold

import (
	"encoding/base64"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/internal/check"
)

var update = flag.Bool("update", false, "rewrite the golden files")

var newNow = time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)

var generatedKey = regexp.MustCompile(`(?m)^(\w+_KEY=)[A-Za-z0-9+/]{43}=$`)

func writeTestFile(t *testing.T, dir, name, body string) {
	t.Helper()
	name = filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(name), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// rewrite replaces old, which the file must have, with new.
func rewrite(t *testing.T, dir, name, old, new string) {
	t.Helper()
	src := readFile(t, dir, name)
	if !strings.Contains(src, old) {
		t.Fatalf("%s has no %q:\n%s", name, old, src)
	}
	writeTestFile(t, dir, name, strings.Replace(src, old, new, 1))
}

// newFiles are the files of the app origo new --with writes.
func newFiles(t *testing.T, with ...string) map[string]string {
	t.Helper()
	p, err := NewProject(Project{Name: "demo", Module: "example.com/demo", Version: "v0.5.0", With: with, Now: newNow})
	if err != nil {
		t.Fatalf("--with=%s: %v", strings.Join(with, ","), err)
	}
	return planned(p)
}

// TestRecipes compares the files each recipe changes in an app with a CLI and HTTP to its
// golden file, but for the channels and the database, which TestNewProjectBuilds covers.
func TestRecipes(t *testing.T) {
	base := []string{"http", "cli", "mcp", "ws", "cron", "db", "sqlite", "grpc"}
	before := newFiles(t, "http", "cli")
	for _, r := range Recipes {
		if slices.Contains(base, r.Name) {
			continue
		}
		t.Run(r.Name, func(t *testing.T) {
			after := newFiles(t, "http", "cli", r.Name)
			var got strings.Builder
			for _, name := range slices.Sorted(maps.Keys(after)) {
				if after[name] != before[name] {
					fmt.Fprintf(&got, "-- %s --\n%s\n", name, generatedKey.ReplaceAllString(after[name], "$1(generated)"))
				}
			}
			golden(t, "with/"+strings.ReplaceAll(r.Name, "/", "_"), got.String())
		})
	}
}

func TestNewEnv(t *testing.T) {
	p, err := NewProject(Project{Name: "demo", Version: "v0.5.0", With: []string{"http", "hash"}, Now: newNow})
	if err != nil {
		t.Fatal(err)
	}
	files := planned(p)
	_, key, _ := strings.Cut(files[".env"], "HASH_KEY=")
	key, _, _ = strings.Cut(key, "\n")
	if b, err := base64.StdEncoding.DecodeString(key); err != nil || len(b) != 32 {
		t.Fatalf("HASH_KEY is %d bytes, %v", len(b), err)
	}
	if files[".env"] != strings.Replace(files[".env.example"], "HASH_KEY=\n", "HASH_KEY="+key+"\n", 1) {
		t.Error(".env is not the example with a key")
	}
	var out strings.Builder
	if p.Print(&out); strings.Contains(out.String()+p.Next, key) {
		t.Errorf("the key is printed:\n%s", &out)
	}
	for _, f := range p.Files {
		if f.Path == envFile && f.Mode != 0o600 {
			t.Errorf(".env has mode %v", f.Mode)
		}
	}
	for _, c := range []struct {
		with []string
		want string
	}{{[]string{"http", "session"}, "SESSION_DRIVER=memory"}, {[]string{"auth"}, "SESSION_DRIVER=database"}} {
		if env := newFiles(t, c.with...)[".env"]; !strings.Contains(env, "\n"+c.want+"\n") {
			t.Errorf("--with=%s lacks %s:\n%s", c.with, c.want, env)
		}
	}
}

func TestNewDocker(t *testing.T) {
	if got := newFiles(t, "cli", "sqlite", "docker")[".dockerignore"]; got != ".env*\n.git\nstorage\ndemo.db*\n" {
		t.Errorf(".dockerignore:\n%s", got)
	}
	// Without HTTP there is no port.
	if got := newFiles(t, "cli", "docker")["Dockerfile"]; strings.Contains(got, "PORT") || strings.Contains(got, "EXPOSE") || !strings.Contains(got, "\nENV APP_ENV=production\nENTRYPOINT [\"/app\"]\n") {
		t.Errorf("Dockerfile:\n%s", got)
	}
}

// In a module of one word, the default of origo new, the imports of the app stay together.
func TestNewShortModule(t *testing.T) {
	p, err := NewProject(Project{Name: "shop", Version: "v0.5.0", Now: newNow})
	if err != nil {
		t.Fatal(err)
	}
	want := "\n\n\t\"shop/app\"\n\t\"shop/database/migrations\"\n\t\"shop/routes\"\n)"
	if boot := planned(p)["bootstrap/bootstrap.go"]; !strings.Contains(boot, want) {
		t.Errorf("bootstrap.go:\n%s", boot)
	}
}

// TestFetchReplaced requires the modules of a checkout, and those they require.
func TestFetchReplaced(t *testing.T) {
	checkout := t.TempDir()
	writeTestFile(t, checkout, "auth/go.mod", "module github.com/go-origo/origo/auth\n\nrequire (\n\tgithub.com/go-origo/origo v0.5.0\n\tgithub.com/go-origo/origo/hash v0.5.0\n\tgithub.com/go-origo/origo/grpc v0.5.0\n)\n")
	d := projectData{Project: Project{Replace: checkout + "/"}}
	const auth, hash = origoPath + "/auth", origoPath + "/hash"
	want := []string{"mod", "edit", "-require=" + auth + "@v0.0.0", "-replace=" + auth + "=" + d.checkout() + "/auth", "-require=" + hash + "@v0.0.0", "-replace=" + hash + "=" + d.checkout() + "/hash"}
	if got := d.fetch("replace (\n\t"+origoPath+"/grpc => ../grpc\n)\n", []string{auth}); !slices.Equal(got, want) {
		t.Errorf("got  %v\nwant %v", got, want)
	}
}

// install runs the go commands of p, as origo new does.
func install(t *testing.T, dir string, p *Plan) {
	t.Helper()
	for _, args := range p.Run {
		goCmd(t, dir, args...)
	}
}

// builds vets, tests and checks the app in dir, and returns the output of its tests.
func builds(t *testing.T, dir string) string {
	t.Helper()
	goCmd(t, dir, "vet", "./...")
	out := goCmd(t, dir, "test", "-count=1", "-v", "./...")
	diags, err := check.Analyze(t.Context(), dir, "./...")
	if err != nil || len(diags) > 0 {
		t.Fatalf("origo check: %v %v", diags, err)
	}
	return out
}

// bootstrapTest builds the whole app of bootstrap.Options.
const bootstrapTest = `package bootstrap_test

import (
	"testing"

	"github.com/go-origo/origo"
	origotest "github.com/go-origo/origo/testing"

	"example.com/demo/bootstrap"
)

func TestOptions(t *testing.T) {
	opts := bootstrap.Options()
	opts.Env = origo.NewEnv(map[string]string{%s})
	c := origotest.New(t, opts)
	c.CLI("hello", "--name", "Ada").OK().JSON("message", "Hello, Ada!")
	c.HTTP("GET /up").OK()
}
`

// TestNewWithBuilds builds and tests apps with every feature. The drivers are only
// selected, never called.
func TestNewWithBuilds(t *testing.T) {
	if testing.Short() {
		t.Skip("builds generated projects")
	}
	dsn := os.Getenv("ORIGO_TEST_POSTGRES_DSN")
	for name, c := range map[string]struct {
		with []string
		env  string
		deps bool
		run  bool // the accounts test needs no server
	}{
		"modules": {[]string{"http", "cli", "mail/resend", "drive", "session", "cache"}, `"MAIL_DRIVER": "resend", "MAIL_URL": "resend://re_test", "DRIVE_DRIVER": "local", "DRIVE_ROOT": t.TempDir()`, false, false},
		"sqlite": {[]string{"sqlite", "auth", "queue", "mail/ses", "session/database", "session/redis", "cache/redis", "cache/database", "drive/s3", "broker/redis", "grpc"},
			`"SESSION_DRIVER": "database", "CACHE_DRIVER": "redis", "CACHE_URL": "redis://localhost:6379/0", "DATABASE_URL": "sqlite://:memory:"`, true, true},
		"postgres": {[]string{"auth", "queue", "cache/database", "session/database", "broker/postgres"}, `"CACHE_DRIVER": "database", "CACHE_URL": "cache"`, true, dsn != ""},
	} {
		t.Run(name, func(t *testing.T) {
			if c.deps {
				needsDeps(t, []string{"db"})
			}
			t.Setenv("DATABASE_URL", dsn)
			if dsn == "" || name == "sqlite" { // set but empty is an error, and SQLite is in memory without it
				_ = os.Unsetenv("DATABASE_URL")
			}
			dir := installed(t, Project{With: c.with})
			writeTestFile(t, dir, "bootstrap/bootstrap_test.go", fmt.Sprintf(bootstrapTest, c.env))
			out := builds(t, dir)
			if !strings.Contains(out, "--- PASS: TestOptions") || c.run && !strings.Contains(out, "--- PASS: TestAccounts") {
				t.Errorf("the tests did not run:\n%s", out)
			}
		})
	}
}
