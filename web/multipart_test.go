package web_test

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/boot"
	"github.com/go-origo/origo/web"
	"github.com/go-origo/origo/web/middleware"
)

// net/http removes the temporary files of a multipart form only from the request it
// made, so whatever passes a copy on must hand the form back.
func TestMultipartFilesAreRemoved(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	files := func() int {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Error(err)
		}
		return len(entries)
	}
	upload := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1); err != nil {
			t.Error(err)
		}
		if files() == 0 {
			t.Error("no temporary file")
		}
	})
	app := boot.New(core.App{}, web.New(web.Config{}))
	app.HTTP("POST /upload").Handler(upload)
	raw, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}

	for name, h := range map[string]http.Handler{
		"raw handler": raw,
		"RequestID":   middleware.RequestID()(upload),
	} {
		t.Run(name, func(t *testing.T) {
			var body bytes.Buffer
			form := multipart.NewWriter(&body)
			part, err := form.CreateFormFile("f", "f.txt")
			if err != nil {
				t.Fatal(err)
			}
			_, _ = part.Write(bytes.Repeat([]byte("x"), 1024))
			_ = form.Close()

			srv := httptest.NewServer(h)
			defer srv.Close()
			res, err := srv.Client().Post(srv.URL+"/upload", form.FormDataContentType(), &body)
			if err != nil {
				t.Fatal(err)
			}
			_ = res.Body.Close()
			if res.StatusCode != http.StatusOK {
				t.Fatal(res.Status)
			}
			srv.Close() // waits for the request to finish, removal included
			if n := files(); n != 0 {
				t.Errorf("%d temporary files left", n)
			}
		})
	}
}
