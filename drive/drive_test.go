package drive_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/drive"
	"github.com/go-origo/origo/drive/drivetest"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
)

func TestOperations(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	opts := origo.Options[core.App]{Env: origo.NewEnv(nil), Config: origo.Config{Channels: []core.Channel{web.New(web.Config{})}},
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			c := origo.Section[drive.Config](cfg)
			c.Disks = map[string]drive.DiskConfig{"public": {Visibility: drive.Public, BaseURL: "https://example.com/files"}}
		},
		Register: func(a *core.App) {
			a.HTTP("POST /test").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				check := func(err error) {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
				}
				check(drive.Put(ctx, "dir/a.txt", []byte("hello")))
				check(drive.PutStream(ctx, "dir/sub/b", bytes.NewBufferString("world")))
				p, err := drive.PutFile(ctx, "uploads", "test.txt", bytes.NewBufferString("upload"))
				check(err)
				b, err := drive.Get(ctx, p)
				check(err)
				if string(b) != "upload" {
					t.Fatalf("get: %q", b)
				}
				r, info, err := drive.Open(ctx, "dir/a.txt")
				check(err)
				b, err = io.ReadAll(r)
				check(err)
				check(r.Close())
				if string(b) != "hello" || !info.ModTime.Equal(now) {
					t.Fatalf("open: %q %+v", b, info)
				}
				info, err = drive.Stat(ctx, "dir/a.txt")
				check(err)
				if info.Size != 5 {
					t.Fatal(info)
				}
				exists, err := drive.Exists(ctx, "dir/a.txt")
				check(err)
				if !exists {
					t.Fatal("missing file")
				}
				missing, err := drive.Missing(ctx, "absent")
				check(err)
				if !missing {
					t.Fatal("unexpected file")
				}
				flat, err := drive.List(ctx, "dir")
				check(err)
				all, err := drive.List(ctx, "dir", drive.Recursive())
				check(err)
				if len(flat) != 1 || len(all) != 2 {
					t.Fatalf("list: %v %v", flat, all)
				}
				check(drive.Copy(ctx, "dir/a.txt", "copy"))
				check(drive.Move(ctx, "copy", "moved"))
				check(drive.SetVisibility(ctx, "moved", drive.Public))
				check(drive.Delete(ctx, "moved"))
				check(drive.DeleteDirectory(ctx, "dir"))
				pub := drive.Disk("public")
				check(pub.Put(ctx, "x", []byte("x")))
				u, err := pub.URL(ctx, "x")
				check(err)
				if u != "https://example.com/files/x?disk=public" {
					t.Fatal(u)
				}
				if _, err := drive.URL(ctx, p); !errors.Is(err, drive.ErrUnsupported) {
					t.Fatal(err)
				}
				for _, path := range []string{"", "/abs", "a/../b", `a\b`, "a\x01b"} {
					if err := drive.Put(ctx, path, nil); !errors.Is(err, drive.ErrInvalidPath) {
						t.Errorf("path %q: %v", path, err)
					}
				}
				_, err = drive.Get(ctx, "absent")
				if !errors.Is(err, drive.ErrNotFound) || !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("missing: %v", err)
				}
				if err := drive.Disk("unknown").Put(ctx, "x", nil); !errors.Is(err, drive.ErrUnknownDisk) {
					t.Error(err)
				}
				if err := drive.Put(ctx, "x", []byte("abc"), drive.WithMaxBytes(2)); !errors.Is(err, drive.ErrFileTooLarge) {
					t.Error(err)
				}
				if err := drive.Put(ctx, "x", []byte("abc"), drive.WithAllowedTypes("image/png")); !errors.Is(err, drive.ErrDisallowedType) {
					t.Error(err)
				}
				return core.NoOutput{}, nil
			})
		}}
	origotest.New(t, opts, origotest.WithClock(origotest.FreezeTime(now))).HTTP("POST /test").OK()
	if err := drive.Put(context.Background(), "x", nil); err == nil {
		t.Fatal("outside app succeeded")
	}
}

func TestInvalidConfig(t *testing.T) {
	for name, config := range map[string]drive.Config{
		"visibility": {Visibility: "invalid"}, "url": {BaseURL: ":bad"}, "root": {Driver: drive.Local}, "driver": {Driver: "unknown"}, "limit": {MaxFileBytes: -1}, "key": {SigningKey: "secret"}, "previous": {PreviousSigningKeys: []string{"secret"}}, "disk": {Disks: map[string]drive.DiskConfig{"INVALID": {}}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := origo.New(origo.Options[core.App]{Env: origo.NewEnv(nil), Configure: func(cfg *origo.Config, _ *origo.Env) { *origo.Section[drive.Config](cfg) = config }})
			if err == nil {
				t.Fatal("invalid config accepted")
			}
		})
	}
}

type closingStore struct {
	*drive.MemoryStore
	closed bool
}

func (s *closingStore) Close() error { s.closed = true; return nil }

func TestModuleInspectionAndStop(t *testing.T) {
	builtin := func(vars map[string]string, args ...string) (int, string) {
		t.Helper()
		var out, errOut bytes.Buffer
		_, code := origo.Builtin(origo.Options[core.App]{Env: origo.NewEnv(vars)}, args, &out, &errOut)
		return code, out.String() + errOut.String()
	}
	code, out := builtin(map[string]string{"DRIVE_BASE_URL": "http://example.com", "DRIVE_DISKS": "public,exports"}, "deploy:check")
	if code != 0 {
		t.Fatal(out)
	}
	for _, want := range []string{"memory", "http", "DRIVE_SIGNING_KEY"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q: %s", want, out)
		}
	}
	key := base64.StdEncoding.EncodeToString(make([]byte, 32))
	const noKey, noPath, noHost = "DRIVE_SIGNING_KEY is not set", "BaseURL has no path", "URLs of its files have no host"
	for _, tc := range []struct {
		vars                  map[string]string
		noKey, noPath, noHost bool
	}{
		{map[string]string{"DRIVE_DRIVER": "local", "DRIVE_ROOT": "storage"}, true, false, true},
		{map[string]string{"DRIVE_DRIVER": "local", "DRIVE_ROOT": "storage", "DRIVE_SIGNING_KEY": key}, false, false, true},
		{map[string]string{"DRIVE_DRIVER": "local", "DRIVE_ROOT": "storage", "DRIVE_SIGNING_KEY": key, "DRIVE_DISKS": "a", "DRIVE_A_DRIVER": "local", "DRIVE_A_ROOT": "a", "DRIVE_BASE_URL": "https://api.test/storage"}, false, false, false},
		{map[string]string{"DRIVE_SERVE": "false"}, false, false, false},
		{map[string]string{"DRIVE_SERVE": "false", "DRIVE_BASE_URL": "https://files.test"}, true, false, false},
		{map[string]string{"DRIVE_BASE_URL": "https://api.test/", "DRIVE_SIGNING_KEY": key}, false, true, false},
		{map[string]string{"DRIVE_BASE_URL": "https://api.test/files", "DRIVE_SIGNING_KEY": key}, false, false, false},
		{map[string]string{"DRIVE_DISKS": "a", "DRIVE_A_BASE_URL": "https://api.test", "DRIVE_SIGNING_KEY": key}, false, true, false},
		{map[string]string{"DRIVE_DISKS": "a", "DRIVE_A_BASE_URL": "https://api.test", "DRIVE_A_SERVE": "false", "DRIVE_SIGNING_KEY": key}, false, false, false},
	} {
		code, out := builtin(tc.vars, "deploy:check")
		if code != 0 || strings.Contains(out, noKey) != tc.noKey || strings.Contains(out, noPath) != tc.noPath || strings.Contains(out, noHost) != tc.noHost {
			t.Errorf("deploy:check with %v: %d %s", tc.vars, code, out)
		}
	}
	code, out = builtin(map[string]string{"DRIVE_DISKS": "public,exports", "DRIVE_SIGNING_KEY": base64.StdEncoding.EncodeToString(make([]byte, 32))}, "about")
	if code != 0 || !strings.Contains(out, "memory") || !strings.Contains(out, "public") || !strings.Contains(out, "exports") || strings.Contains(out, base64.StdEncoding.EncodeToString(make([]byte, 32))) {
		t.Fatalf("about: %d %s", code, out)
	}
	store := &closingStore{MemoryStore: drive.NewMemoryStore()}
	app, err := origo.New(origo.Options[core.App]{Env: origo.NewEnv(nil), Configure: func(cfg *origo.Config, _ *origo.Env) {
		c := origo.Section[drive.Config](cfg)
		c.Driver = "custom"
		c.URL = "secret"
		c.Drivers = []drive.Driver{{Name: "custom", Open: func(string) (drive.Store, error) { return store, nil }}}
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !store.closed {
		t.Fatal("store not closed")
	}
}

func TestDriverHooks(t *testing.T) {
	type opening struct {
		vars  map[string]string
		store *closingStore
	}
	var opened []opening
	hooks := drive.Driver{
		Name: "hooks",
		Vars: []string{"HOOKS_KEY", "HOOKS_EMPTY", "HOOKS_UNSET"},
		OpenVars: func(_ string, vars map[string]string) (drive.Store, error) {
			if vars["HOOKS_KEY"] == "" {
				return nil, errors.New("set HOOKS_KEY")
			}
			store := &closingStore{MemoryStore: drive.NewMemoryStore()}
			opened = append(opened, opening{vars, store})
			return store, nil
		},
		Validate: func(url string) error {
			if url != "good" {
				return errors.New("use good")
			}
			return nil
		},
		Deploy: func(string) []string { return []string{"clear text"} },
	}
	options := func(vars map[string]string, d drive.Driver) origo.Options[core.App] {
		return origo.Options[core.App]{Env: origo.NewEnv(vars), EnvPrefix: "APP_", Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[drive.Config](cfg).Drivers = []drive.Driver{d}
		}}
	}
	vars := map[string]string{
		"APP_DRIVE_DRIVER": "hooks", "APP_DRIVE_URL": "good",
		"APP_DRIVE_DISKS": "exports", "APP_DRIVE_EXPORTS_DRIVER": "hooks", "APP_DRIVE_EXPORTS_URL": "good",
		"HOOKS_KEY": "secret-value", "HOOKS_EMPTY": "",
	}
	app, err := origo.New(options(vars, hooks))
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(opened) == 0 {
		t.Error("OpenVars not called")
	}

	builtin := func(command string) string {
		var out, errOut bytes.Buffer
		origo.Builtin(options(vars, hooks), []string{command}, &out, &errOut)
		return out.String() + errOut.String()
	}
	check, deploy := builtin("env:check"), builtin("deploy:check")
	for _, name := range hooks.Vars {
		if !strings.Contains(check, name) {
			t.Errorf("env:check does not list %s:\n%s", name, check)
		}
	}
	for _, label := range []string{"DRIVE_DRIVER: clear text", "DRIVE_EXPORTS_DRIVER: clear text"} {
		if !strings.Contains(deploy, label) {
			t.Errorf("deploy:check does not show %q:\n%s", label, deploy)
		}
	}
	if strings.Contains(check+deploy, "secret-value") {
		t.Error("an inspection command shows a variable")
	}
	for _, o := range opened {
		if !maps.Equal(o.vars, map[string]string{"HOOKS_KEY": "secret-value"}) {
			t.Errorf("OpenVars got %v", o.vars)
		}
		if !o.store.closed {
			t.Error("a store was left open")
		}
	}
	delete(vars, "HOOKS_KEY")
	for _, command := range []string{"env:check", "deploy:check"} {
		if out := builtin(command); !strings.Contains(out, "set HOOKS_KEY") {
			t.Errorf("%s does not report the missing variable:\n%s", command, out)
		}
	}

	replaced := options(vars, hooks)
	replaced.Configure = func(cfg *origo.Config, _ *origo.Env) {
		*origo.Section[drive.Config](cfg) = drive.Config{Driver: "hooks", URL: "good", Drivers: []drive.Driver{hooks}}
	}
	if _, err := origo.New(replaced); err == nil || !strings.Contains(err.Error(), "instead of replacing") {
		t.Errorf("New with a replaced Config = %v", err)
	}

	lax := hooks
	lax.Validate = nil
	for name, tc := range map[string]struct {
		driver    drive.Driver
		url, want string
	}{
		"bad URL":                {hooks, "bad", "default disk: use good"},
		"empty URL":              {hooks, "", `driver "hooks" requires a URL: use good`},
		"empty without Validate": {lax, "", `driver "hooks" requires a URL`},
		"nothing to open":        {drive.Driver{Name: "hooks"}, "good", "nil Open"},
	} {
		_, err := origo.New(options(map[string]string{"APP_DRIVE_DRIVER": "hooks", "APP_DRIVE_URL": tc.url}, tc.driver))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: New = %v, want %q", name, err, tc.want)
		}
	}
}

func TestEnvironment(t *testing.T) {
	root := t.TempDir()
	vars := map[string]string{"DRIVE_DRIVER": "local", "DRIVE_ROOT": root, "DRIVE_BASE_URL": "https://example.com", "DRIVE_VISIBILITY": "public", "DRIVE_MAX_FILE_BYTES": "123", "DRIVE_DISKS": "public,exports", "DRIVE_PUBLIC_DRIVER": "memory", "DRIVE_PUBLIC_BASE_URL": "https://example.com/public", "DRIVE_PUBLIC_VISIBILITY": "public", "DRIVE_EXPORTS_DRIVER": "local", "DRIVE_EXPORTS_ROOT": root, "DRIVE_EXPORTS_VISIBILITY": "private"}
	app, err := origo.New(origo.Options[core.App]{Env: origo.NewEnv(vars), Configure: func(cfg *origo.Config, _ *origo.Env) {
		c := origo.Section[drive.Config](cfg)
		if c.Driver != "local" || c.Root != root || c.BaseURL != vars["DRIVE_BASE_URL"] || c.Visibility != drive.Public || c.MaxFileBytes != 123 {
			t.Errorf("default config: %+v", c)
		}
		if c.Disks["public"].BaseURL != vars["DRIVE_PUBLIC_BASE_URL"] || c.Disks["public"].Visibility != drive.Public || c.Disks["exports"].Root != root || c.Disks["exports"].Visibility != drive.Private {
			t.Errorf("disks: %+v", c.Disks)
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// DRIVE_DRIVER=local is all a local .env needs.
func TestLocalRoot(t *testing.T) {
	t.Chdir(t.TempDir())
	opts := func(vars map[string]string) origo.Options[core.App] {
		return origo.Options[core.App]{Env: origo.NewEnv(vars), Config: origo.Config{Channels: []core.Channel{web.New(web.Config{})}}, Register: func(a *core.App) {
			a.HTTP("POST /files").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				err := drive.Put(ctx, "a.txt", []byte("a"))
				return core.NoOutput{}, err
			})
		}}
	}
	origotest.New(t, opts(map[string]string{"DRIVE_DRIVER": "local"})).HTTP("POST /files").OK()
	if data, err := os.ReadFile("storage/app/private/a.txt"); err != nil || string(data) != "a" {
		t.Errorf("file = %q, %v", data, err)
	}
	_, err := origo.New(opts(map[string]string{"DRIVE_DISKS": "exports", "DRIVE_EXPORTS_DRIVER": "local"}))
	if err == nil || !strings.Contains(err.Error(), "set DRIVE_EXPORTS_ROOT") {
		t.Errorf("New with a disk without root = %v", err)
	}
}

func TestLocalStoreContract(t *testing.T) {
	s, err := drive.NewLocalStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	drivetest.Run(t, s)
}

type truncatedReader struct {
	data []byte
	done bool
}

func (r *truncatedReader) Read(p []byte) (int, error) {
	if r.done {
		return 0, io.ErrUnexpectedEOF
	}
	r.done = true
	n := copy(p, r.data)
	return n, io.ErrUnexpectedEOF
}

func TestPutStreamRejectsUnexpectedEOF(t *testing.T) {
	var cmd *core.Command[core.NoInput, core.NoOutput]
	app, err := origo.New(origo.Options[core.App]{
		Env: origo.NewEnv(nil),
		Register: func(a *core.App) {
			cmd = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				err := drive.PutStream(ctx, "cut.txt", &truncatedReader{data: []byte("partial")})
				if !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Fatalf("got %v, want io.ErrUnexpectedEOF", err)
				}
				ok, err := drive.Exists(ctx, "cut.txt")
				if err != nil || ok {
					t.Fatalf("truncated file should not be stored: exists=%v err=%v", ok, err)
				}
				return core.NoOutput{}, nil
			})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close(t.Context()) })
	if _, err := cmd.Call(t.Context(), core.NoInput{}); err != nil {
		t.Fatal(err)
	}
}
