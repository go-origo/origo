package drive_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/drive"
)

func TestSignedServing(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))
	var cmd *core.Command[core.NoInput, core.NoOutput]
	var handler http.Handler
	app, err := origo.New(origo.Options[core.App]{Env: origo.NewEnv(nil), Configure: func(c *origo.Config, _ *origo.Env) {
		d := origo.Section[drive.Config](c)
		d.SigningKey = key
		d.BaseURL = "http://example.test/files"
		d.Now = func() time.Time { return now }
		d.Disks = map[string]drive.DiskConfig{"public": {Driver: drive.Memory, Visibility: drive.Public}}
	}, Routes: func(a *core.App) {
		cmd = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			if err := drive.Put(ctx, "file.txt", []byte("hello")); err != nil {
				t.Fatal(err)
			}
			signed, err := drive.TemporaryURL(ctx, "file.txt", time.Minute, drive.WithDownloadFilename("file.txt"), drive.WithResponseContentType("text/example"))
			if err != nil {
				t.Fatal(err)
			}
			request := func(method, target, body, ct string) *httptest.ResponseRecorder {
				r := httptest.NewRequest(method, target, strings.NewReader(body))
				if ct != "" {
					r.Header.Set("Content-Type", ct)
				}
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, r)
				return w
			}
			for _, method := range []string{"GET", "HEAD"} {
				w := request(method, signed, "", "")
				if w.Code != 200 || w.Header().Get("Content-Type") != "text/example" || w.Header().Get("X-Content-Type-Options") != "nosniff" || w.Header().Get("Cache-Control") != "private, no-store" || w.Header().Get("Content-Disposition") != `attachment; filename="file.txt"` || (method == "GET" && w.Body.String() != "hello") || (method == "HEAD" && w.Body.Len() != 0) {
					t.Fatalf("%s: %d %v %q", method, w.Code, w.Header(), w.Body.String())
				}
			}
			for _, field := range []string{"sig", "expires", "ct", "disk", "path"} {
				u, _ := url.Parse(signed)
				if field == "path" {
					u.Path = "/files/other"
				} else {
					q := u.Query()
					if field == "disk" {
						q.Set(field, "public")
					} else {
						q.Set(field, q.Get(field)+"x")
					}
					u.RawQuery = q.Encode()
				}
				if w := request("GET", u.String(), "", ""); w.Code != 403 {
					t.Errorf("tampered %s: %d", field, w.Code)
				}
			}
			upload, err := drive.TemporaryUploadURL(ctx, "up.txt", time.Minute, drive.WithContentType("text/plain"), drive.WithMaxBytes(4))
			if err != nil {
				t.Fatal(err)
			}
			for _, tc := range []struct {
				body, ct string
				code     int
			}{{"ok", "text/plain", 204}, {"ok", "image/png", 415}, {"12345", "text/plain", 413}} {
				if w := request("PUT", upload.URL, tc.body, tc.ct); w.Code != tc.code {
					t.Errorf("put: %d want %d", w.Code, tc.code)
				}
			}
			u, _ := url.Parse(upload.URL)
			q := u.Query()
			q.Set("sig", "invalid")
			u.RawQuery = q.Encode()
			if w := request("PUT", u.String(), "ok", "text/plain"); w.Code != 403 {
				t.Errorf("tampered put: %d", w.Code)
			}
			got, err := drive.Get(ctx, "up.txt")
			if err != nil || string(got) != "ok" {
				t.Fatalf("upload: %q %v", got, err)
			}
			if err := drive.Disk("public").Put(ctx, "p", []byte("p")); err != nil {
				t.Fatal(err)
			}
			if err := drive.Disk("public").Put(ctx, "private", []byte("p"), drive.WithVisibility(drive.Private)); err != nil {
				t.Fatal(err)
			}
			for _, tc := range []struct {
				url  string
				code int
			}{{"/files/p?disk=public", 200}, {"/files/private?disk=public", 403}, {"/files/file.txt", 403}} {
				if w := request("GET", tc.url, "", ""); w.Code != tc.code {
					t.Errorf("public %s: %d", tc.url, w.Code)
				}
			}
			now = now.Add(time.Minute + time.Second)
			if w := request("GET", signed, "", ""); w.Code != 403 {
				t.Errorf("expired get: %d", w.Code)
			}
			if w := request("PUT", upload.URL, "ok", "text/plain"); w.Code != 403 {
				t.Errorf("expired put: %d", w.Code)
			}
			return core.NoOutput{}, nil
		})
	}})
	if err != nil {
		t.Fatal(err)
	}
	handler, err = drive.ServeHandler(app, drive.ServeOptions{AllowUpload: true, AllowPublic: true})
	if err != nil {
		t.Fatal(err)
	}
	disabled, err := drive.ServeHandler(app, drive.ServeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	disabled.ServeHTTP(w, httptest.NewRequest("PUT", "/files/file?sig=x", nil))
	if w.Code != 405 {
		t.Errorf("disabled upload: %d", w.Code)
	}
	if _, err = cmd.Call(t.Context(), core.NoInput{}); err != nil {
		t.Fatal(err)
	}
}

func TestPutUpload(t *testing.T) {
	var cmd *core.Command[core.NoInput, core.NoOutput]
	_, err := origo.New(origo.Options[core.App]{Env: origo.NewEnv(nil), Routes: func(a *core.App) {
		cmd = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			header := func(name string, data []byte) *multipart.FileHeader {
				var b bytes.Buffer
				w := multipart.NewWriter(&b)
				part, e := w.CreateFormFile("file", name)
				if e != nil {
					t.Fatal(e)
				}
				if _, e = part.Write(data); e != nil {
					t.Fatal(e)
				}
				if e = w.Close(); e != nil {
					t.Fatal(e)
				}
				r := httptest.NewRequest("POST", "/", &b)
				r.Header.Set("Content-Type", w.FormDataContentType())
				if e = r.ParseMultipartForm(1 << 20); e != nil {
					t.Fatal(e)
				}
				t.Cleanup(func() { _ = r.MultipartForm.RemoveAll() })
				return r.MultipartForm.File["file"][0]
			}
			png := append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 32)...)
			p, e := drive.PutUpload(ctx, "dir", header("ok.png", png), drive.WithAllowedTypes("image/png"))
			if e != nil || !strings.HasPrefix(p, "dir/") || !strings.HasSuffix(p, ".png") {
				t.Fatalf("png: %s %v", p, e)
			}
			if _, e = drive.PutUpload(ctx, "dir", header("evil.png", []byte("text")), drive.WithAllowedTypes("image/png")); !errors.Is(e, drive.ErrDisallowedType) {
				t.Errorf("disguised: %v", e)
			}
			if _, e = drive.PutUpload(ctx, "dir", header("a.txt", []byte("large")), drive.WithMaxBytes(2)); !errors.Is(e, drive.ErrFileTooLarge) {
				t.Errorf("large: %v", e)
			}
			p, e = drive.PutUpload(ctx, "dir", header("../../foo.bar.txt", []byte("x")))
			if e != nil || !strings.HasPrefix(p, "dir/") || !strings.HasSuffix(p, ".txt") || strings.Contains(p, "..") {
				t.Errorf("filename: %s %v", p, e)
			}
			return core.NoOutput{}, nil
		})
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = cmd.Call(t.Context(), core.NoInput{}); err != nil {
		t.Fatal(err)
	}
}

func TestSigningKeyRotationAndMissingKey(t *testing.T) {
	oldKey := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))
	newKey := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{2}, 32))
	store := drive.NewMemoryStore()
	var signed string
	makeApp := func(key string, previous []string, fn func(context.Context)) (*core.App, *core.Command[core.NoInput, core.NoOutput]) {
		t.Helper()
		var cmd *core.Command[core.NoInput, core.NoOutput]
		app, err := origo.New(origo.Options[core.App]{Env: origo.NewEnv(nil), Configure: func(c *origo.Config, _ *origo.Env) {
			d := origo.Section[drive.Config](c)
			d.SigningKey = key
			d.PreviousSigningKeys = previous
			d.BaseURL = "http://example.test/files"
			d.Store = store
		}, Routes: func(a *core.App) {
			cmd = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				fn(ctx)
				return core.NoOutput{}, nil
			})
		}})
		if err != nil {
			t.Fatal(err)
		}
		return app, cmd
	}
	_, old := makeApp(oldKey, nil, func(ctx context.Context) {
		if err := drive.Put(ctx, "f", []byte("old")); err != nil {
			t.Fatal(err)
		}
		var err error
		signed, err = drive.TemporaryURL(ctx, "f", time.Hour)
		if err != nil {
			t.Fatal(err)
		}
	})
	if _, err := old.Call(t.Context(), core.NoInput{}); err != nil {
		t.Fatal(err)
	}
	rotated, _ := makeApp(newKey, []string{oldKey}, func(context.Context) {})
	h, err := drive.ServeHandler(rotated, drive.ServeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", signed, nil))
	if w.Code != 200 || w.Body.String() != "old" {
		t.Fatalf("rotation: %d %q", w.Code, w.Body.String())
	}
	_, missing := makeApp("", nil, func(ctx context.Context) {
		if _, err := drive.TemporaryURL(ctx, "f", time.Hour); !errors.Is(err, drive.ErrNoSigningKey) {
			t.Errorf("missing key: %v", err)
		}
		if _, err := drive.TemporaryUploadURL(ctx, "f", time.Hour); !errors.Is(err, drive.ErrNoSigningKey) {
			t.Errorf("missing upload key: %v", err)
		}
	})
	if _, err := missing.Call(t.Context(), core.NoInput{}); err != nil {
		t.Fatal(err)
	}
}
