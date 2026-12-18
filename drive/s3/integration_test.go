package s3_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/drive"
	"github.com/go-origo/origo/drive/drivetest"
	"github.com/go-origo/origo/drive/s3"
)

// integrationStore opens the server of the integration tests, which skip
// without it, under a prefix of its own that is emptied afterwards.
func integrationStore(t *testing.T) (store drive.Store, useACL bool) {
	t.Helper()
	raw := os.Getenv("ORIGO_TEST_S3_URL")
	if raw == "" {
		t.Skip("ORIGO_TEST_S3_URL not set")
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal("ORIGO_TEST_S3_URL is not valid")
	}
	useACL = u.Query().Get("acl") == "true"
	u.Path = path.Join("/", u.Path, "origo-test-"+strings.ToLower(rand.Text()))
	store, err = s3.Driver.Open(u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		files, err := store.List(context.Background(), "", true)
		if err != nil {
			t.Error(err)
		}
		for _, f := range files {
			if err := store.Delete(context.Background(), f.Path); err != nil {
				t.Error(err)
			}
		}
	})
	return store, useACL
}

// noACL stands in for visibility on a server without object ACLs (MinIO, R2,
// Bucket Owner Enforced), so the rest of the contract still runs against it.
type noACL struct {
	drive.Store
	vis map[string]drive.Visibility
}

func (s noACL) SetVisibility(ctx context.Context, p string, vis drive.Visibility) error {
	s.vis[p] = vis
	return ctx.Err()
}

func (s noACL) Stat(ctx context.Context, p string) (drive.FileInfo, error) {
	info, err := s.Store.Stat(ctx, p)
	if v, ok := s.vis[p]; ok {
		info.Visibility = v
	}
	return info, err
}

func TestIntegrationContract(t *testing.T) {
	store, useACL := integrationStore(t)
	if !useACL {
		if err := store.SetVisibility(t.Context(), "x", drive.Public); !errors.Is(err, drive.ErrUnsupported) {
			t.Errorf("SetVisibility without acl=true = %v", err)
		}
		store = noACL{store, map[string]drive.Visibility{}}
	}
	drivetest.Run(t, store)
}

func read(t *testing.T, store drive.Store, p string) []byte {
	t.Helper()
	r, _, err := store.Open(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestIntegrationMultipart(t *testing.T) {
	store, _ := integrationStore(t)
	data := make([]byte, 2*s3.DefaultPartSize+1)
	_, _ = rand.Read(data)
	err := store.Put(t.Context(), "big", struct{ io.Reader }{bytes.NewReader(data)}, drive.PutOptions{ContentType: "application/x-test"})
	if err != nil {
		t.Fatal(err)
	}
	if got := read(t, store, "big"); !bytes.Equal(got, data) {
		t.Fatalf("read %d bytes that differ from the %d written", len(got), len(data))
	}
	info, err := store.Stat(t.Context(), "big")
	if err != nil || info.Size != int64(len(data)) || info.ContentType != "application/x-test" {
		t.Errorf("Stat = %+v, %v", info, err)
	}
	// Over the cap after the first part: nothing is left behind.
	err = store.Put(t.Context(), "over", bytes.NewReader(data), drive.PutOptions{MaxBytes: s3.DefaultPartSize + 1})
	if !errors.Is(err, drive.ErrFileTooLarge) {
		t.Errorf("Put over MaxBytes = %v", err)
	}
	if _, err := store.Stat(t.Context(), "over"); !errors.Is(err, drive.ErrNotFound) {
		t.Errorf("Stat after it = %v", err)
	}
}

func send(t *testing.T, method, target string, headers map[string]string, body string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, target, strings.NewReader(body))
	if err != nil {
		t.Fatal("invalid presigned URL")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	client := &http.Client{Timeout: 30 * time.Second}
	res, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s of a presigned URL failed", method)
	}
	defer func() { _ = res.Body.Close() }()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res, string(data)
}

func TestIntegrationPresigned(t *testing.T) {
	store, _ := integrationStore(t)
	signer := store.(drive.Signer)

	up, err := signer.TemporaryUploadURL(t.Context(), "dir/up.txt", time.Minute, drive.PutOptions{ContentType: "text/plain"})
	if err != nil {
		t.Fatal(err)
	}
	if res, _ := send(t, up.Method, up.URL, map[string]string{"Content-Type": "text/html"}, "x"); res.StatusCode != http.StatusForbidden {
		t.Errorf("upload with another content type = %s", res.Status)
	}
	if res, body := send(t, up.Method, up.URL, up.Headers, "uploaded"); res.StatusCode != http.StatusOK {
		t.Fatalf("upload = %s %s", res.Status, body)
	}
	if got := read(t, store, "dir/up.txt"); string(got) != "uploaded" {
		t.Fatalf("stored %q", got)
	}

	get, err := signer.TemporaryURL(t.Context(), "dir/up.txt", time.Minute,
		drive.URLOptions{DownloadFilename: "report.csv", ContentType: "text/csv"})
	if err != nil {
		t.Fatal(err)
	}
	res, body := send(t, http.MethodGet, get, nil, "")
	if res.StatusCode != http.StatusOK || body != "uploaded" || res.Header.Get("Content-Type") != "text/csv" ||
		res.Header.Get("Content-Disposition") != `attachment; filename="report.csv"` {
		t.Errorf("download = %s %v %q", res.Status, res.Header, body)
	}
}
