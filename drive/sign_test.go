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
	}, Register: func(a *core.App) {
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
				if w := request("GET", u.String(), "", ""); w.Code != 404 {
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
			}{{"ok", "text/plain", 204}, {"ok", "image/png", 403}, {"12345", "text/plain", 413}} {
				if w := request("PUT", upload.URL, tc.body, tc.ct); w.Code != tc.code {
					t.Errorf("put: %d want %d", w.Code, tc.code)
				}
			}
			u, _ := url.Parse(upload.URL)
			q := u.Query()
			q.Set("sig", "invalid")
			u.RawQuery = q.Encode()
			if w := request("PUT", u.String(), "ok", "text/plain"); w.Code != 404 {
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
			}{{"/files/p?disk=public", 200}, {"/files/private?disk=public", 404}, {"/files/file.txt", 404}} {
				if w := request("GET", tc.url, "", ""); w.Code != tc.code {
					t.Errorf("public %s: %d", tc.url, w.Code)
				}
			}
			now = now.Add(time.Minute + time.Second)
			if w := request("GET", signed, "", ""); w.Code != 404 {
				t.Errorf("expired get: %d", w.Code)
			}
			if w := request("PUT", upload.URL, "ok", "text/plain"); w.Code != 404 {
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
	_, err := origo.New(origo.Options[core.App]{Env: origo.NewEnv(nil), Register: func(a *core.App) {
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
		}, Register: func(a *core.App) {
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

func TestSignedURLsEscapingNamedDiskUploadPolicyAndVerify(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32))
	pngBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 13, 'I', 'H', 'D', 'R'}

	var handler, dedicated http.Handler
	var cmd *core.Command[core.NoInput, core.NoOutput]
	app, err := origo.New(origo.Options[core.App]{
		Env: origo.NewEnv(nil),
		Configure: func(c *origo.Config, _ *origo.Env) {
			d := origo.Section[drive.Config](c)
			d.SigningKey = key
			d.BaseURL = "http://example.test/files"
			d.Now = func() time.Time { return now }
			d.Disks = map[string]drive.DiskConfig{
				"public": {
					Driver:     drive.Memory,
					BaseURL:    "http://example.test/files",
					Visibility: drive.Public,
				},
			}
		},
		Register: func(a *core.App) {
			cmd = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				// 1. Spoofed .png must fail WithAllowedTypes("image/png").
				for name, body := range map[string][]byte{
					"binary-junk.png": {0x00, 0x01, 0x02, 0x03},
					"ascii-junk.png":  []byte("junk"),
					"empty.png":       nil,
				} {
					if err := drive.Put(ctx, name, body, drive.WithAllowedTypes("image/png")); !errors.Is(err, drive.ErrDisallowedType) {
						t.Errorf("spoofed %s: got %v, want ErrDisallowedType", name, err)
					}
				}
				if err := drive.Put(ctx, "real.png", pngBytes, drive.WithAllowedTypes("image/png")); err != nil {
					t.Fatalf("real png: %v", err)
				}

				// 2. Spaces & non-ASCII paths must not double-escape in URL / TemporaryURL.
				const special = "docs/my file é.txt"
				if err := drive.Disk("public").Put(ctx, special, []byte("hello café")); err != nil {
					t.Fatal(err)
				}
				pubURL, err := drive.Disk("public").URL(ctx, special)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(pubURL, "%25") {
					t.Fatalf("double-escaped public URL: %s", pubURL)
				}
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, pubURL, nil))
				if rec.Code != http.StatusOK || rec.Body.String() != "hello café" {
					t.Fatalf("named public URL via shared ServeHandler: %d %q (%s)", rec.Code, rec.Body.String(), pubURL)
				}

				// Also verify dedicated per-disk mount without ?disk=.
				u, _ := url.Parse(pubURL)
				u.Path = strings.Replace(u.Path, "/files/", "/public/", 1)
				u.RawQuery = ""
				rec = httptest.NewRecorder()
				dedicated.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, u.String(), nil))
				if rec.Code != http.StatusOK || rec.Body.String() != "hello café" {
					t.Fatalf("dedicated public mount: %d %q", rec.Code, rec.Body.String())
				}

				// Signed GET with spaces & UTF-8 + VerifyURL.
				if err := drive.Put(ctx, special, []byte("secret café")); err != nil {
					t.Fatal(err)
				}
				signed, err := drive.TemporaryURL(ctx, special, time.Minute)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(signed, "%25") {
					t.Fatalf("double-escaped signed URL: %s", signed)
				}
				if err := drive.VerifyURL(ctx, http.MethodGet, signed); err != nil {
					t.Fatalf("VerifyURL valid: %v", err)
				}
				if err := drive.VerifyURL(ctx, http.MethodPut, signed); !errors.Is(err, drive.ErrInvalidSignature) {
					t.Fatalf("VerifyURL wrong method: %v", err)
				}
				if err := drive.VerifyURL(ctx, http.MethodGet, signed+"x"); !errors.Is(err, drive.ErrInvalidSignature) {
					t.Fatalf("VerifyURL tampered: %v", err)
				}
				rec = httptest.NewRecorder()
				handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, signed, nil))
				if rec.Code != http.StatusOK || rec.Body.String() != "secret café" {
					t.Fatalf("signed GET special path: %d %q", rec.Code, rec.Body.String())
				}

				// 3. Signed PUT honoring WithVisibility and WithAllowedTypes.
				up, err := drive.TemporaryUploadURL(ctx, "avatars/pic.png", time.Minute,
					drive.WithVisibility(drive.Public),
					drive.WithAllowedTypes("image/png"),
				)
				if err != nil {
					t.Fatal(err)
				}
				if err := drive.VerifyURL(ctx, http.MethodPut, up.URL); err != nil {
					t.Fatalf("VerifyURL upload: %v", err)
				}
				// Junk bytes rejected with 415.
				rec = httptest.NewRecorder()
				handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, up.URL, bytes.NewReader([]byte{0, 1, 2, 3})))
				if rec.Code != http.StatusUnsupportedMediaType {
					t.Fatalf("spoofed signed PUT: %d", rec.Code)
				}
				// Real PNG accepted and stored with Public visibility.
				rec = httptest.NewRecorder()
				handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, up.URL, bytes.NewReader(pngBytes)))
				if rec.Code != http.StatusNoContent {
					t.Fatalf("valid signed PUT: %d %s", rec.Code, rec.Body.String())
				}
				fi, err := drive.Stat(ctx, "avatars/pic.png")
				if err != nil {
					t.Fatal(err)
				}
				if fi.Visibility != drive.Public {
					t.Fatalf("signed PUT visibility = %q, want public", fi.Visibility)
				}

				// 4. Expiry returned by VerifyURL.
				now = now.Add(2 * time.Minute)
				if err := drive.VerifyURL(ctx, http.MethodGet, signed); !errors.Is(err, drive.ErrExpiredURL) {
					t.Fatalf("VerifyURL expired: %v", err)
				}
				return core.NoOutput{}, nil
			})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close(t.Context()) })
	handler, err = drive.ServeHandler(app, drive.ServeOptions{Prefix: "/files/", AllowUpload: true, AllowPublic: true})
	if err != nil {
		t.Fatal(err)
	}
	dedicated, err = drive.ServeHandler(app, drive.ServeOptions{Prefix: "/public/", Disk: "public", AllowPublic: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cmd.Call(t.Context(), core.NoInput{}); err != nil {
		t.Fatal(err)
	}
}
