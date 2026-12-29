package origo

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/web"
)

func envCheckOptions(vars map[string]string) Options[core.App] {
	return Options[core.App]{
		Config: Config{Channels: []core.Channel{web.New(web.Config{})}},
		Env:    NewEnv(vars),
		Configure: func(_ *Config, env *Env) {
			_ = env.Require("API_KEY")
			_ = env.Require("DB_PASSWORD")
			_ = env.String("FEATURE", "")
		},
		// An unclosed chain fails Build: env:check must not get that far.
		Register: func(a *core.App) { a.HTTP("GET /x") },
	}
}

func envCheckJSON(t *testing.T, o Options[core.App], args ...string) (envReport, int, string) {
	t.Helper()
	_, code, out, errOut := runBuiltin(t, o, append([]string{"env:check", "--json"}, args...)...)
	var r envReport
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		t.Fatalf("exit %d: %v: %s%s", code, err, out, errOut)
	}
	return r, code, out
}

func varOf(r envReport, name string) envVar {
	for _, v := range r.Vars {
		if v.Name == name {
			return v
		}
	}
	return envVar{}
}

func TestEnvCheckReportsWithoutValues(t *testing.T) {
	o := envCheckOptions(map[string]string{
		"DB_PASSWORD":         "hunter2-secret",
		"HTTP_MAX_BODY_BYTES": "lots-secret",
		"FEATURE":             "",
	})
	r, code, out := envCheckJSON(t, o, "--example=")
	if code != 1 || r.OK {
		t.Fatalf("exit %d, ok %v, want a failure", code, r.OK)
	}
	for name, want := range map[string]envVar{
		"API_KEY":             {Name: "API_KEY", Status: "missing", Required: true},
		"DB_PASSWORD":         {Name: "DB_PASSWORD", Status: "set", Required: true, Source: "options"},
		"HTTP_MAX_BODY_BYTES": {Name: "HTTP_MAX_BODY_BYTES", Status: "invalid", Source: "options"},
		"FEATURE":             {Name: "FEATURE", Status: "empty", Source: "options"},
		"HTTP_ADDR":           {Name: "HTTP_ADDR", Status: "unset"},
	} {
		if got := varOf(r, name); got != want {
			t.Errorf("%s = %+v, want %+v", name, got, want)
		}
	}
	if !slices.Equal(r.Problems, []string{"API_KEY is missing", "HTTP_MAX_BODY_BYTES is invalid"}) {
		t.Errorf("problems = %q", r.Problems)
	}
	_, _, text, _ := runBuiltin(t, o, "env:check")
	for _, s := range []string{out, text} {
		if strings.Contains(s, "secret") {
			t.Fatalf("output contains a value:\n%s", s)
		}
	}
	if !strings.Contains(text, "API_KEY") || !strings.Contains(text, "missing") {
		t.Fatalf("text output:\n%s", text)
	}
}

func TestEnvCheckPasses(t *testing.T) {
	o := envCheckOptions(map[string]string{"API_KEY": "k", "DB_PASSWORD": "p"})
	r, code, _ := envCheckJSON(t, o, "--example=")
	if code != 0 || !r.OK || len(r.Problems) != 0 {
		t.Fatalf("exit %d: %+v", code, r)
	}
}

func TestEnvCheckStartsNoModule(t *testing.T) {
	log := &lifeLog{}
	o := lifeOptions(log, nil)
	if _, code, _, errOut := runBuiltin(t, o, "env:check", "--example="); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if got := log.get(); len(got) != 0 {
		t.Fatalf("env:check called %v", got)
	}
}

func TestEnvCheckExample(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env.example")
	if err := os.WriteFile(path, []byte("API_KEY=\nOLD_SETTING=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	o := envCheckOptions(map[string]string{"API_KEY": "k", "DB_PASSWORD": "p"})
	r, code, _ := envCheckJSON(t, o, "--example="+path)
	if code != 0 || r.Example == nil {
		t.Fatalf("exit %d: %+v", code, r)
	}
	if !slices.Equal(r.Example.Undocumented, []string{"DB_PASSWORD"}) || !slices.Equal(r.Example.Unread, []string{"OLD_SETTING"}) {
		t.Fatalf("example = %+v", r.Example)
	}
	if r, _, _ := envCheckJSON(t, o, "--example="+filepath.Join(t.TempDir(), "none")); r.Example != nil {
		t.Fatalf("a missing example file was compared: %+v", r.Example)
	}
}

func TestEnvCheckSources(t *testing.T) {
	dir := t.TempDir()
	dotEnv := filepath.Join(dir, ".env")
	if err := os.WriteFile(dotEnv, []byte("API_KEY=from-file\nDB_PASSWORD=from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DB_PASSWORD", "from-process")
	o := envCheckOptions(nil)
	o.Env = ReadEnvFile(dotEnv).With(map[string]string{"FEATURE": "on"})
	r, code, _ := envCheckJSON(t, o, "--example=")
	if code != 0 {
		t.Fatalf("exit %d: %+v", code, r)
	}
	for name, want := range map[string]string{"API_KEY": ".env", "DB_PASSWORD": "process", "FEATURE": "options"} {
		if got := varOf(r, name).Source; got != want {
			t.Errorf("%s source = %q, want %q", name, got, want)
		}
	}
}

func TestEnvCheckSyntaxErrorHidesText(t *testing.T) {
	dotEnv := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(dotEnv, []byte("API_KEY=\"secret-text\" trailing-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	o := envCheckOptions(nil)
	o.Env = ReadEnvFile(dotEnv)
	r, code, out := envCheckJSON(t, o, "--example=")
	if code != 1 || !slices.Contains(r.Problems, dotEnv+":1: invalid syntax") || strings.Contains(out, "secret") {
		t.Fatalf("exit %d: %s", code, out)
	}
}

// An error recorded on Options.Env before origo reads it has no lookup of its own,
// but New fails on it, so env:check must too.
func TestEnvCheckReportsErrorsRecordedEarlier(t *testing.T) {
	env := NewEnv(nil)
	_ = env.Require("PORT")
	o := envCheckOptions(map[string]string{"API_KEY": "k", "DB_PASSWORD": "p"})
	o.Env = env.With(map[string]string{"API_KEY": "k", "DB_PASSWORD": "p"})
	r, code, _ := envCheckJSON(t, o, "--example=")
	if code != 1 || r.OK || !slices.Contains(r.Problems, "PORT is missing") || varOf(r, "PORT").Status != "missing" {
		t.Fatalf("exit %d: %+v", code, r)
	}
}

func TestNilEnvRequire(t *testing.T) {
	var env *Env
	if got := env.Require("X"); got != "" {
		t.Fatalf("Require = %q", got)
	}
	if got := env.Int("X", 3); got != 3 {
		t.Fatalf("Int = %d", got)
	}
}
