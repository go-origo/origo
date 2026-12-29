package drive_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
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

var (
	signingKey = base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	png        = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")
	frozen     = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
)

// files is an app with drive and nothing of it wired, on a server a test calls.
type files struct {
	t       *testing.T
	url     string
	handler http.Handler
	run     func(func(context.Context))
	clock   *origotest.Clock
}

func serveFiles(t *testing.T, vars map[string]string, routes ...func(*core.App)) *files {
	t.Helper()
	clock := origotest.FreezeTime(frozen)
	f := &files{t: t, clock: clock}
	var body func(context.Context)
	var cmd *core.Command[core.NoInput, core.NoOutput]
	app, err := origo.New(origo.Options[core.App]{
		Env:    origo.NewEnv(vars),
		Config: origo.Config{Channels: []core.Channel{web.New(web.Config{})}, Clock: clock.Now},
		Register: func(a *core.App) {
			cmd = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				body(ctx)
				return core.NoOutput{}, nil
			})
			for _, r := range routes {
				r(a)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close(context.Background()) })
	h, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	f.url, f.handler = srv.URL, h
	f.run = func(fn func(context.Context)) {
		t.Helper()
		body = fn
		if _, err := cmd.Call(t.Context(), core.NoInput{}); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

type reply struct {
	code   int
	header http.Header
	body   string
}

// do sends the path and query of target to the server, with headers as pairs.
func (f *files) do(method, target, body string, headers ...string) reply {
	f.t.Helper()
	req, err := http.NewRequestWithContext(f.t.Context(), method, f.url+target, strings.NewReader(body))
	if err != nil {
		f.t.Fatal(err)
	}
	for i := 0; i < len(headers); i += 2 {
		req.Header.Add(headers[i], headers[i+1])
	}
	res, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		f.t.Fatal(err)
	}
	return reply{res.StatusCode, res.Header, string(b)}
}

func (f *files) want(code int, method, target, body string, headers ...string) reply {
	f.t.Helper()
	r := f.do(method, target, body, headers...)
	if r.code != code {
		f.t.Errorf("%s %s = %d %q, want %d", method, target, r.code, r.body, code)
	}
	return r
}

func (f *files) put(disk, path string, data []byte, opts ...drive.PutOption) {
	f.t.Helper()
	f.run(func(ctx context.Context) {
		if err := drive.Disk(disk).Put(ctx, path, data, opts...); err != nil {
			f.t.Fatal(err)
		}
	})
}

func (f *files) temporary(disk, path string, opts ...drive.URLOption) (link string) {
	f.t.Helper()
	f.run(func(ctx context.Context) {
		var err error
		if link, err = drive.Disk(disk).TemporaryURL(ctx, path, time.Minute, opts...); err != nil {
			f.t.Fatal(err)
		}
	})
	return link
}

func (f *files) upload(path string, opts ...drive.PutOption) (up drive.SignedUpload) {
	f.t.Helper()
	f.run(func(ctx context.Context) {
		var err error
		if up, err = drive.TemporaryUploadURL(ctx, path, time.Minute, opts...); err != nil {
			f.t.Fatal(err)
		}
	})
	return up
}

func env(pairs ...string) map[string]string {
	vars := map[string]string{"DRIVE_SIGNING_KEY": signingKey}
	for i := 0; i < len(pairs); i += 2 {
		vars[pairs[i]] = pairs[i+1]
	}
	return vars
}

func TestServesFilesWithoutARoute(t *testing.T) {
	for _, driver := range []string{drive.Memory, drive.Local} {
		t.Run(driver, func(t *testing.T) {
			f := serveFiles(t, env(
				"DRIVE_DRIVER", driver, "DRIVE_ROOT", t.TempDir(),
				"DRIVE_DISKS", "public", "DRIVE_PUBLIC_DRIVER", driver, "DRIVE_PUBLIC_ROOT", t.TempDir(), "DRIVE_PUBLIC_VISIBILITY", "public",
			))
			f.put("", "a b/é.txt", []byte("private"))
			f.put("", "open.txt", []byte("public file, private disk"), drive.WithVisibility(drive.Public))
			f.put("public", "logo.png", png)
			f.put("public", "draft.png", png, drive.WithVisibility(drive.Private))

			link := f.temporary("", "a b/é.txt")
			if !strings.HasPrefix(link, "/storage/a%20b/%C3%A9.txt?") {
				t.Fatalf("TemporaryURL = %s", link)
			}
			r := f.want(200, "GET", link, "")
			if r.body != "private" || r.header.Get("Cache-Control") != "private, no-store" || r.header.Get("X-Content-Type-Options") != "nosniff" {
				t.Errorf("signed GET: %q %v", r.body, r.header)
			}
			var public string
			f.run(func(ctx context.Context) {
				if err := drive.VerifyURL(ctx, "GET", link); err != nil {
					t.Errorf("VerifyURL: %v", err)
				}
				var err error
				if public, err = drive.Disk("public").URL(ctx, "logo.png"); err != nil || public != "/storage/logo.png?disk=public" {
					t.Fatalf("URL = %q, %v", public, err)
				}
			})
			r = f.want(200, "GET", public, "")
			if r.body != string(png) || r.header.Get("Content-Type") != "image/png" || r.header.Get("Content-Disposition") != `inline; filename="logo.png"` || r.header.Get("Cache-Control") != "" {
				t.Errorf("public GET: %q %v", r.body, r.header)
			}
			hint := f.want(404, "GET", "/storage/absent", "")
			for _, target := range []string{
				"/storage/a%20b/%C3%A9.txt", "/storage/open.txt", "/storage/logo.png", "/storage/draft.png?disk=public",
				"/storage/logo.png?disk=nosuch", "/storage/", "/storage/a%20b", "/storage/a%20b/", "/storage/logo.png?disk=public&sig=x",
				"/storage/logo.png/x?disk=public",
			} {
				if r := f.want(404, "GET", target, ""); r.body != hint.body {
					t.Errorf("GET %s says %q, unlike a missing file", target, r.body)
				}
			}
			f.want(404, "GET", f.temporary("", "absent"), "")
			f.want(200, "GET", f.temporary("public", "draft.png"), "")
			if r := f.want(405, "POST", "/storage/logo.png", ""); r.header.Get("Allow") != "GET, HEAD, PUT" {
				t.Errorf("Allow = %q", r.header.Get("Allow"))
			}
		})
	}
}

func TestServedSignatures(t *testing.T) {
	f := serveFiles(t, env("DRIVE_DISKS", "other"))
	f.put("", "a", []byte("a"))
	f.put("", "b", []byte("b"))
	f.put("other", "a", []byte("other"))
	link := f.temporary("", "a", drive.WithInlineFilename("a.pdf"), drive.WithResponseContentType("application/pdf"))
	f.want(200, "GET", link, "")
	up := f.upload("a")
	change := func(link, key, value string) string {
		u, err := url.Parse(link)
		if err != nil {
			t.Fatal(err)
		}
		q := u.Query()
		if value == "" {
			q.Del(key)
		} else {
			q.Set(key, value)
		}
		u.RawQuery = q.Encode()
		return u.String()
	}
	for name, target := range map[string]string{
		"path": strings.Replace(link, "/a?", "/b?", 1), "disk": change(link, "disk", "other"),
		"expires": change(link, "expires", "99999999999"), "bad expires": change(link, "expires", "x"),
		"type": change(link, "ct", "text/html"), "download": change(link, "download", "x"), "inline": change(link, "inline", "x"),
		"no inline": change(link, "inline", ""), "moved line": change(change(link, "ct", ""), "inline", "a.pdf\napplication/pdf"),
		"signature": change(link, "sig", "AAAA"), "malformed": change(link, "sig", "!"), "empty": change(link, "sig", "") + "&sig=",
		"upload": up.URL,
	} {
		if r := f.want(404, "GET", target, ""); t.Failed() {
			t.Fatalf("%s: %q", name, r.body)
		}
	}
	for _, target := range []string{link, "/storage/a", change(up.URL, "max", "999999"), change(up.URL, "vis", "public"), change(up.URL, "types", "text/html")} {
		f.want(404, "PUT", target, "changed")
	}
	f.clock.Travel(time.Minute)
	f.want(200, "GET", link, "")
	f.clock.Travel(time.Second)
	f.want(404, "GET", link, "")
	f.want(404, "PUT", up.URL, "late")
	f.run(func(ctx context.Context) {
		if got, err := drive.Get(ctx, "a"); err != nil || string(got) != "a" {
			t.Errorf("a = %q, %v", got, err)
		}
		for _, opt := range []drive.URLOption{drive.WithInlineFilename("a\nb"), drive.WithDownloadFilename("a\r"), drive.WithResponseContentType("text/plain\r\nX: 1")} {
			if _, err := drive.TemporaryURL(ctx, "a", time.Minute, opt); !errors.Is(err, drive.ErrInvalidPath) {
				t.Errorf("control character: %v", err)
			}
		}
	})
}

// The links drive v0.4.0 signed keep working.
func TestSignaturesOfV040(t *testing.T) {
	f := serveFiles(t, env("DRIVE_BASE_URL", "http://api.test/files"))
	f.want(204, "PUT", "/files/a?ct=text%2Fplain&expires=1780315260&max=9&sig=hvHTGImJlxchWbpfP_crC2-6WMxXGY3wyH4uPfw8PJs&types=text%2F%2A&vis=private", "hello", "Content-Type", "text/plain")
	r := f.want(200, "GET", "/files/a?ct=text%2Fplain&download=b.txt&expires=1780315260&sig=QKa-9hyS0426z4BaG2aqHKjETyrt8idFdwIJezVkYH4", "")
	if r.body != "hello" || r.header.Get("Content-Disposition") != `attachment; filename="b.txt"` {
		t.Errorf("GET: %q %v", r.body, r.header)
	}
}

func TestServedUploadLimits(t *testing.T) {
	root := t.TempDir()
	f := serveFiles(t, env("DRIVE_DRIVER", "local", "DRIVE_ROOT", root, "DRIVE_MAX_FILE_BYTES", "2000000"))
	up := f.upload("avatars/1", drive.WithContentType("image/png"), drive.WithMaxBytes(20))
	if up.Method != http.MethodPut || up.Headers["Content-Type"] != "image/png" {
		t.Fatalf("upload = %+v", up)
	}
	f.want(204, up.Method, up.URL, string(png), "Content-Type", "image/png")
	f.want(413, "PUT", up.URL, strings.Repeat("x", 21), "Content-Type", "image/png")
	f.want(403, "PUT", up.URL, "x")
	f.want(403, "PUT", up.URL, "x", "Content-Type", "text/plain")
	f.want(403, "PUT", up.URL, "x", "Content-Type", "image/png", "Content-Type", "text/html")
	if got, err := os.ReadFile(filepath.Join(root, "avatars", "1")); err != nil || !bytes.Equal(got, png) {
		t.Errorf("stored %q, %v", got, err)
	}
	// Past the 1 MiB of web.Config.MaxBodyBytes, up to MaxFileBytes.
	up = f.upload("video")
	f.want(204, "PUT", up.URL, strings.Repeat("v", 1900000), "Content-Type", "application/x-www-form-urlencoded")
	f.want(413, "PUT", up.URL, strings.Repeat("v", 2000001))
	up = f.upload("typed.png", drive.WithAllowedTypes("image/*"))
	f.want(415, "PUT", up.URL, "text")
	f.want(204, "PUT", up.URL, string(png))
	f.want(404, "PUT", "/storage/typed.png", "unsigned")
	up = f.upload("csv", drive.WithContentType("text/csv; charset=utf-8"))
	f.want(204, "PUT", up.URL, "a,b", "Content-Type", "text/csv; charset=utf-8")
}

func TestServedRangesAndConditions(t *testing.T) {
	for _, driver := range []string{drive.Memory, drive.Local} {
		t.Run(driver, func(t *testing.T) {
			f := serveFiles(t, env("DRIVE_DRIVER", driver, "DRIVE_ROOT", t.TempDir(), "DRIVE_VISIBILITY", "public"))
			f.put("", "video.mp4", []byte("0123456789"))
			const target = "/storage/video.mp4"
			full := f.want(200, "GET", target, "")
			etag, modified := full.header.Get("ETag"), full.header.Get("Last-Modified")
			if full.body != "0123456789" || etag == "" || modified == "" || full.header.Get("Accept-Ranges") != "bytes" {
				t.Fatalf("GET: %q %v", full.body, full.header)
			}
			if r := f.want(206, "GET", target, "", "Range", "bytes=3-5"); r.body != "345" || r.header.Get("Content-Range") != "bytes 3-5/10" {
				t.Errorf("range: %q %v", r.body, r.header)
			}
			if r := f.want(206, "GET", target, "", "Range", "bytes=8-", "If-Range", etag); r.body != "89" {
				t.Errorf("resumed: %q", r.body)
			}
			f.want(200, "GET", target, "", "Range", "bytes=8-", "If-Range", `"old"`)
			f.want(416, "GET", target, "", "Range", "bytes=20-")
			if r := f.want(200, "HEAD", target, ""); r.body != "" || r.header.Get("Content-Length") != "10" {
				t.Errorf("HEAD: %q %v", r.body, r.header)
			}
			f.want(200, "HEAD", f.temporary("", "video.mp4"), "")
			f.want(304, "GET", target, "", "If-None-Match", etag)
			f.want(200, "GET", target, "", "If-None-Match", `"old"`)
			f.want(304, "GET", target, "", "If-Modified-Since", modified)
			f.want(412, "GET", target, "", "If-Match", `"old"`)
			f.clock.Travel(time.Hour)
			f.put("", "video.mp4", []byte("9876543210"))
			if driver == drive.Memory { // the clock of a local file is the file system's
				f.want(200, "GET", target, "", "If-Modified-Since", modified)
			}
			f.want(200, "GET", target, "", "If-None-Match", etag)
		})
	}
}

func TestServedHeaders(t *testing.T) {
	f := serveFiles(t, env("DRIVE_VISIBILITY", "public"))
	svg := `<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`
	f.put("", "logo.svg", []byte(svg))
	f.put("", "page", []byte("<html><script>alert(1)</script></html>"))
	f.put("", "feed", []byte(`<?xml version="1.0"?><feed/>`))
	f.put("", "report", []byte("%PDF-1.7"))
	for target, want := range map[string][2]string{
		"/storage/logo.svg": {"image/svg+xml", `attachment; filename="logo.svg"`},
		"/storage/page":     {"text/html", `attachment; filename="page"`},
		"/storage/feed":     {"text/xml", `attachment; filename="feed"`},
		"/storage/report":   {"application/pdf", `inline; filename="report"`},
		f.temporary("", "logo.svg", drive.WithInlineFilename("x.svg")):                                    {"image/svg+xml", `attachment; filename="x.svg"`},
		f.temporary("", "report", drive.WithResponseContentType("Application/XHTML+xml")):                 {"Application/XHTML+xml", `attachment; filename="report"`},
		f.temporary("", "report", drive.WithDownloadFilename("Q1 & Q2.pdf")):                              {"application/pdf", `attachment; filename="Q1 & Q2.pdf"`},
		f.temporary("", "report", drive.WithInlineFilename("Résumé.pdf")):                                 {"application/pdf", `inline; filename="R_sum_.pdf"; filename*=UTF-8''R%C3%A9sum%C3%A9.pdf`},
		f.temporary("", "report", drive.WithInlineFilename(`a"; x="100%.pdf`)):                            {"application/pdf", `inline; filename="a_; x=_100.pdf"; filename*=UTF-8''a%22%3B%20x%3D%22100%25.pdf`},
		f.temporary("", "report", drive.WithDownloadFilename("../../etc/passwd")):                         {"application/pdf", `attachment; filename="passwd"`},
		f.temporary("", "report", drive.WithDownloadFilename("..")):                                       {"application/pdf", `attachment; filename="report"`},
		f.temporary("", "report", drive.WithDownloadFilename("a.pdf"), drive.WithInlineFilename("b.pdf")): {"application/pdf", `inline; filename="b.pdf"`},
	} {
		r := f.want(200, "GET", target, "")
		if got := [2]string{r.header.Get("Content-Type"), r.header.Get("Content-Disposition")}; got != want {
			t.Errorf("GET %s: %q, want %q", target, got, want)
		}
		if r.header.Get("X-Content-Type-Options") != "nosniff" || !strings.HasPrefix(r.header.Get("Content-Security-Policy"), "sandbox;") {
			t.Errorf("GET %s: %v", target, r.header)
		}
	}
}

func TestServedPaths(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	f := serveFiles(t, env("DRIVE_DRIVER", "local", "DRIVE_ROOT", root, "DRIVE_VISIBILITY", "public"))
	f.put("", "dir/file", []byte("file"))
	f.put("", ".env", []byte("dot"))
	f.put("", "dir/.git/config", []byte("dot"))
	for name, link := range map[string]string{"link": filepath.Join(outside, "secret"), "linkdir": outside} {
		if err := os.Symlink(link, filepath.Join(root, name)); err != nil {
			t.Skipf("symlink: %v", err)
		}
	}
	f.want(200, "GET", "/storage/dir/file", "")
	f.want(200, "GET", "/storage/dir%2Ffile", "")
	for _, target := range []string{
		"/storage/link", "/storage/linkdir", "/storage/linkdir/secret", "/storage/dir", "/storage/.env", "/storage/dir/.git/config", "/storage/%2Eenv",
		"/storage/..%2F..%2Fetc%2Fpasswd", "/storage/dir%5Cfile", "/storage/a%00b", "/storage/dir%2F%2Ffile", "/storage/%2Fetc%2Fpasswd",
	} {
		f.want(404, "GET", target, "")
	}
	f.want(404, "GET", f.temporary("", "linkdir/secret"), "")
	f.run(func(ctx context.Context) {
		if _, err := drive.URL(ctx, "dir/.git/config"); !errors.Is(err, drive.ErrUnsupported) {
			t.Errorf("URL of a dot file: %v", err)
		}
		if _, err := drive.TemporaryUploadURL(ctx, ".htaccess", time.Minute); !errors.Is(err, drive.ErrUnsupported) {
			t.Errorf("upload URL of a dot file: %v", err)
		}
	})
}

func TestServedDisksOnTheirOwnPaths(t *testing.T) {
	f := serveFiles(t, env(
		"DRIVE_VISIBILITY", "public", "DRIVE_DISKS", "images,nested,off,bare",
		"DRIVE_IMAGES_BASE_URL", "http://api.test/my%20images", "DRIVE_IMAGES_VISIBILITY", "public",
		"DRIVE_NESTED_BASE_URL", "http://api.test/storage/nested/",
		"DRIVE_OFF_VISIBILITY", "public", "DRIVE_OFF_SERVE", "false",
		"DRIVE_BARE_VISIBILITY", "public", "DRIVE_BARE_BASE_URL", "http://api.test",
	))
	for _, disk := range []string{"", "images", "nested", "off", "bare"} {
		f.put(disk, "a", []byte("disk "+disk), drive.WithVisibility(drive.Public))
	}
	f.put("", "nested/a", []byte("shadowed"))
	if r := f.want(200, "GET", "/my%20images/a", ""); r.body != "disk images" {
		t.Errorf("/my images/a = %q", r.body)
	}
	for _, target := range []string{"/my%20images/a?disk=off", "/storage/a?disk=images", "/storage/a?disk=off", "/storage/nested/a", "/a?disk=bare"} {
		f.want(404, "GET", target, "")
	}
	link := f.temporary("nested", "a")
	if !strings.HasPrefix(link, "http://api.test/storage/nested/a?") {
		t.Fatalf("nested = %s", link)
	}
	if r := f.want(200, "GET", strings.TrimPrefix(link, "http://api.test"), ""); r.body != "disk nested" {
		t.Errorf("nested = %q", r.body)
	}
	f.run(func(ctx context.Context) {
		if _, err := drive.URL(ctx, "nested/a"); !errors.Is(err, drive.ErrUnsupported) {
			t.Errorf("URL beneath another disk: %v", err)
		}
		if _, err := drive.URL(ctx, "nested-other/a"); err != nil {
			t.Errorf("URL beside another disk: %v", err)
		}
		if _, err := drive.Disk("off").TemporaryURL(ctx, "a", time.Minute); !errors.Is(err, drive.ErrUnsupported) {
			t.Errorf("a disk that is off and has no BaseURL: %v", err)
		}
	})
}

func TestAppRoutesWinOverServedFiles(t *testing.T) {
	text := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "route") })
	for pattern, want := range map[string]map[string]string{
		"GET /storage/taken":      {"/storage/taken": "route", "/storage/free": "file"},
		"GET /{path...}":          {"/storage/taken": "file", "/": "route", "/about": "route"},
		"GET /storage/{path...}":  {"/storage/taken": "route"},
		"GET /{lang}/{path...}":   {"/storage/taken": "file", "/en/about": "route"},
		"GET /storage/dir/{p...}": {"/storage/taken": "file", "/storage/dir/free": "route"},
	} {
		t.Run(pattern, func(t *testing.T) {
			f := serveFiles(t, env("DRIVE_VISIBILITY", "public"), func(a *core.App) { a.HTTP(pattern).Handler(text) })
			for _, p := range []string{"taken", "free", "dir/free"} {
				f.put("", p, []byte("file"))
			}
			for target, body := range want {
				if r := f.want(200, "GET", target, ""); r.body != body {
					t.Errorf("GET %s = %q, want %q", target, r.body, body)
				}
			}
			f.want(405, "POST", "/storage/taken", "")
			f.want(204, "PUT", f.upload("taken").URL, "new")
		})
	}
}

// The limit of an upload is for a client that sends nothing, not for a slow one.
func TestSlowUpload(t *testing.T) {
	f := serveFiles(t, env())
	slow := httptest.NewUnstartedServer(f.handler)
	slow.Config.ReadTimeout = 300 * time.Millisecond
	slow.Start()
	t.Cleanup(slow.Close)
	body, sender := io.Pipe()
	go func() {
		for range 8 {
			_, _ = io.WriteString(sender, "part ")
			time.Sleep(100 * time.Millisecond)
		}
		_ = sender.Close()
	}()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, slow.URL+f.upload("video").URL, body)
	if err != nil {
		t.Fatal(err)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusNoContent {
		t.Fatalf("a slow upload = %d", res.StatusCode)
	}
	if r := f.want(200, "GET", f.temporary("", "video"), ""); r.body != strings.Repeat("part ", 8) {
		t.Errorf("stored %q", r.body)
	}
}

// A frontend on another origin needs whole URLs, of the other disks too.
func TestDisksShareTheBaseURL(t *testing.T) {
	disks := env("DRIVE_DISKS", "public,own", "DRIVE_PUBLIC_VISIBILITY", "public", "DRIVE_OWN_VISIBILITY", "public", "DRIVE_OWN_BASE_URL", "http://api.test/own")
	for base, want := range map[string]string{
		"":                       "/storage/logo.png?disk=public",
		"http://api.test/files/": "http://api.test/files/logo.png?disk=public",
		"http://api.test":        "/storage/logo.png?disk=public", // where the default disk is not served
	} {
		vars := maps.Clone(disks)
		vars["DRIVE_BASE_URL"] = base
		f := serveFiles(t, vars)
		f.put("public", "logo.png", png)
		f.put("own", "logo.png", png)
		f.run(func(ctx context.Context) {
			if got, err := drive.Disk("public").URL(ctx, "logo.png"); err != nil || got != want {
				t.Errorf("base %q: URL = %q, %v, want %q", base, got, err, want)
			}
			if got, err := drive.Disk("own").URL(ctx, "logo.png"); err != nil || got != "http://api.test/own/logo.png?disk=own" {
				t.Errorf("base %q: URL of a disk with its own = %q, %v", base, got, err)
			}
		})
		f.want(200, "GET", strings.TrimPrefix(want, "http://api.test"), "")
	}
	// The address of a bucket is not the app's.
	var link *core.Command[core.NoInput, string]
	app, err := origo.New(origo.Options[core.App]{
		Env: origo.NewEnv(env("DRIVE_BASE_URL", "https://cdn.test/a", "DRIVE_DISKS", "public", "DRIVE_PUBLIC_VISIBILITY", "public")),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[drive.Config](cfg).Store = remoteStore{drive.NewMemoryStore()}
		},
		Register: func(a *core.App) {
			link = a.Command(func(ctx context.Context, _ core.NoInput) (string, core.NoErrors) {
				u, err := drive.Disk("public").URL(ctx, "logo.png")
				return u, err
			})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close(context.Background()) })
	if got, err := link.Call(t.Context(), core.NoInput{}); err != nil || got != "/storage/logo.png?disk=public" {
		t.Errorf("beside a remote disk: %q, %v", got, err)
	}
}

// A full or unwritable disk leaves a trace without the signature; what a client
// does wrong leaves none.
func TestServingFailuresAreLogged(t *testing.T) {
	if os.Getuid() == 0 || runtime.GOOS == "windows" {
		t.Skip("the permissions of files do not stop this user")
	}
	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	root := t.TempDir()
	f := serveFiles(t, env("DRIVE_DRIVER", "local", "DRIVE_ROOT", root, "DRIVE_MAX_FILE_BYTES", "100"))
	f.put("", "dir/a", []byte("a"))
	f.want(404, "GET", f.temporary("", "absent"), "")
	f.want(413, "PUT", f.upload("dir/a").URL, strings.Repeat("x", 101))
	f.want(415, "PUT", f.upload("dir/a", drive.WithAllowedTypes("image/*")).URL, "text")

	conn, err := net.Dial("tcp", strings.TrimPrefix(f.url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_, _ = fmt.Fprintf(conn, "PUT %s HTTP/1.1\r\nHost: x\r\nContent-Length: 50\r\n\r\ncut", f.upload("dir/a").URL)
	if err := conn.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if res, err := http.ReadResponse(bufio.NewReader(conn), nil); err != nil || res.StatusCode != http.StatusBadRequest {
		t.Errorf("an upload that was cut off: %v, %v", res, err)
	}
	if log.Len() > 0 {
		t.Errorf("logged for a client's mistake: %s", &log)
	}

	link, up := f.temporary("", "dir/a"), f.upload("dir/b")
	if err := os.Chmod(filepath.Join(root, "dir", "a"), 0); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(root, "dir"), 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, "dir"), 0o700) })
	f.want(500, "GET", link, "")
	f.want(500, "PUT", up.URL, "b")
	got := log.String()
	if strings.Count(got, "level=ERROR") != 2 || strings.Count(got, "permission denied") != 2 || !strings.Contains(got, "path=dir/a") || !strings.Contains(got, "path=dir/b") {
		t.Errorf("log: %s", got)
	}
	if strings.Contains(got, "sig=") || strings.Contains(got, "expires") {
		t.Errorf("the log has the signed URL: %s", got)
	}
}

// An app that serves its files itself, as before this module did, keeps its own handler.
func TestHandMountedServeHandlerWins(t *testing.T) {
	var app *core.App
	byHand := func(opts drive.ServeOptions) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h, err := drive.ServeHandler(app, opts)
			if err != nil {
				t.Error(err)
				return
			}
			w.Header().Set("X-By-Hand", "yes")
			h.ServeHTTP(w, r)
		})
	}
	opts := drive.ServeOptions{AllowPublic: true, AllowUpload: true}
	for name, o := range map[string]origo.Options[core.App]{
		"mount": {Config: origo.Config{Channels: []core.Channel{web.New(web.Config{Mounts: []web.Mount{{Path: "/files/", Handler: byHand(opts)}}})}}},
		"route": {Config: origo.Config{Channels: []core.Channel{web.New(web.Config{})}}, Register: func(a *core.App) {
			a.HTTP("GET /files/{path...}").Handler(byHand(opts))
			a.HTTP("PUT /files/{path...}").Handler(byHand(opts))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			var store drive.Store = drive.NewMemoryStore()
			if err := store.Put(t.Context(), "a", strings.NewReader("a"), drive.PutOptions{Visibility: drive.Public}); err != nil {
				t.Fatal(err)
			}
			o.Env = origo.NewEnv(env("DRIVE_BASE_URL", "http://api.test/files", "DRIVE_VISIBILITY", "public"))
			o.Configure = func(cfg *origo.Config, _ *origo.Env) { origo.Section[drive.Config](cfg).Store = store }
			var err error
			if app, err = origo.New(o); err != nil {
				t.Fatal(err)
			}
			h, err := web.Handler(app)
			if err != nil {
				t.Fatal(err)
			}
			for method, want := range map[string]int{"GET": 200, "PUT": 404} {
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, httptest.NewRequest(method, "/files/a", nil))
				if rec.Code != want || rec.Header().Get("X-By-Hand") != "yes" {
					t.Errorf("%s = %d %v", method, rec.Code, rec.Header())
				}
			}
		})
	}
}

// remoteStore is a Store the app cannot serve and whose reader cannot seek.
type remoteStore struct{ drive.Store }

func (s remoteStore) Open(ctx context.Context, p string) (io.ReadCloser, drive.FileInfo, error) {
	r, info, err := s.Store.Open(ctx, p)
	if err != nil {
		return nil, info, err
	}
	return struct {
		io.Reader
		io.Closer
	}{r, r}, info, nil
}

func TestRouteListShowsServedDisks(t *testing.T) {
	list := func(vars map[string]string, configure func(*drive.Config)) string {
		t.Helper()
		var out, errOut bytes.Buffer
		_, code := origo.Builtin(origo.Options[core.App]{
			Env: origo.NewEnv(vars), Config: origo.Config{Channels: []core.Channel{web.New(web.Config{})}},
			Configure: func(cfg *origo.Config, _ *origo.Env) { configure(origo.Section[drive.Config](cfg)) },
		}, []string{"route:list"}, &out, &errOut)
		if code != 0 {
			t.Fatal(errOut.String())
		}
		return out.String()
	}
	none := func(*drive.Config) {}
	remote := func(c *drive.Config) { c.Store = remoteStore{drive.NewMemoryStore()} }
	for _, tc := range []struct {
		name      string
		vars      map[string]string
		configure func(*drive.Config)
		want      string
	}{
		{"default path", env(), none, "/storage/"},
		{"base URL", env("DRIVE_BASE_URL", "https://api.test/files"), none, "/files/"},
		{"public without a key", map[string]string{"DRIVE_VISIBILITY": "public"}, none, "/storage/"},
		{"private without a key", nil, none, ""},
		{"off", env("DRIVE_SERVE", "false", "DRIVE_DISKS", "b"), none, ""},
		{"no path", env("DRIVE_BASE_URL", "https://files.test"), none, ""},
		{"remote", env("DRIVE_BASE_URL", "https://api.test/files"), remote, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := regexp.MustCompile(`mount \(drive\) +http +(\S+)`).FindStringSubmatch(list(tc.vars, tc.configure))
			if tc.want == "" && got != nil || tc.want != "" && (got == nil || got[1] != tc.want) {
				t.Errorf("mount = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestServeHandlerCopiesFromAStoreThatCannotSeek(t *testing.T) {
	store := remoteStore{drive.NewMemoryStore()}
	if err := store.Put(t.Context(), "a", strings.NewReader("0123"), drive.PutOptions{Visibility: drive.Public}); err != nil {
		t.Fatal(err)
	}
	app, err := origo.New(origo.Options[core.App]{Env: origo.NewEnv(nil), Configure: func(cfg *origo.Config, _ *origo.Env) {
		c := origo.Section[drive.Config](cfg)
		c.Store, c.Visibility = store, drive.Public
	}})
	if err != nil {
		t.Fatal(err)
	}
	h, err := drive.ServeHandler(app, drive.ServeOptions{AllowPublic: true})
	if err != nil {
		t.Fatal(err)
	}
	for method, want := range map[string]string{"GET": "0123", "HEAD": ""} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, "/files/a", nil)
		req.Header.Set("Range", "bytes=1-2")
		h.ServeHTTP(rec, req)
		if rec.Code != 200 || rec.Body.String() != want || rec.Header().Get("Content-Length") != "4" {
			t.Errorf("%s = %d %q %v", method, rec.Code, rec.Body, rec.Header())
		}
	}
}

type user struct{ ID int }

func avatarUpload(ctx context.Context, user *user) (drive.SignedUpload, core.NoErrors) {
	up, err := drive.TemporaryUploadURL(ctx, fmt.Sprintf("avatars/%d", user.ID), 5*time.Minute)
	return up, err
}

// The frontend uploads straight to the disk: the same command works on S3, and
// drivetest answers for either.
func TestAvatarUpload(t *testing.T) {
	for name, vars := range map[string]map[string]string{
		"no base URL":  nil,
		"local":        {"DRIVE_BASE_URL": "http://localhost:8080/storage"},
		"CDN":          {"DRIVE_BASE_URL": "https://cdn.example.com"},
		"not served":   {"DRIVE_BASE_URL": "https://files.example.com/public", "DRIVE_SERVE": "false"},
		"signing key":  {"DRIVE_SIGNING_KEY": signingKey},
		"another disk": {"DRIVE_DISKS": "public", "DRIVE_PUBLIC_BASE_URL": "https://cdn.example.com/", "DRIVE_PUBLIC_SERVE": "false"},
	} {
		t.Run(name, func(t *testing.T) {
			disk := vars["DRIVE_DISKS"]
			opts, files := drivetest.Isolate(origo.Options[core.App]{
				Env:    origo.NewEnv(vars),
				Config: origo.Config{Channels: []core.Channel{web.New(web.Config{})}},
				Register: func(a *core.App) {
					a.HTTP("POST /avatar/upload").Command(func(ctx context.Context, _ core.NoInput) (drive.SignedUpload, core.NoErrors) {
						if disk != "" {
							up, err := drive.Disk(disk).TemporaryUploadURL(ctx, "avatars/1", time.Minute)
							return up, err
						}
						up, err := avatarUpload(ctx, &user{ID: 1})
						return up, err
					})
				},
			})
			if disk != "" {
				files = files.Disk(disk)
			}
			c := origotest.New(t, opts)
			var up drive.SignedUpload
			c.HTTP("POST /avatar/upload").OK().Decode(&up)
			c.HTTP("PUT "+up.URL, origotest.Body(png)).OK()
			drivetest.AssertExists(t, files, "avatars/1")
			drivetest.AssertContent(t, files, "avatars/1", png)
		})
	}
}

// No path a client sends reaches a file outside the root, or a dot file.
func FuzzServedPath(f *testing.F) {
	base := f.TempDir()
	root := filepath.Join(base, "root")
	for name, data := range map[string]string{"secret": "secret", "root/.hidden": "secret", "root/dir/.git/config": "secret", "root/dir/file": "file"} {
		p := filepath.Join(base, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			f.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
			f.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(base, "secret"), filepath.Join(root, "link")); err != nil {
		f.Skipf("symlink: %v", err)
	}
	app, err := origo.New(origo.Options[core.App]{
		Env: origo.NewEnv(env("DRIVE_DRIVER", "local", "DRIVE_ROOT", root, "DRIVE_VISIBILITY", "public")), Config: origo.Config{Channels: []core.Channel{web.New(web.Config{})}},
	})
	if err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() { _ = app.Close(context.Background()) })
	h, err := web.Handler(app)
	if err != nil {
		f.Fatal(err)
	}
	for _, p := range []string{"dir/file", "../secret", "%2e%2e/secret", "dir/../../secret", "link", ".hidden", "dir%2f.git%2fconfig", "/secret", `..\secret`, "dir//file", "\x00"} {
		f.Add(p)
	}
	f.Fuzz(func(t *testing.T, p string) {
		for _, u := range []*url.URL{{Path: "/storage/" + p}, {Path: "/storage/" + p, RawPath: "/storage/" + url.PathEscape(p)}} {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.URL, r.RequestURI = u, u.RequestURI()
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			if strings.Contains(rec.Body.String(), "secret") && !strings.Contains(p, "secret") || rec.Code == http.StatusOK && rec.Body.String() != "file" {
				t.Fatalf("GET %q = %d %q", u, rec.Code, rec.Body)
			}
			if rec.Code >= http.StatusInternalServerError {
				t.Fatalf("GET %q = %d", u, rec.Code)
			}
		}
	})
}
