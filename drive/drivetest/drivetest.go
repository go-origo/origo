// Package drivetest provides an in-memory drive and store contract tests.
package drivetest

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"io/fs"
	"maps"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/drive"
)

// Fake is a concurrency-safe in-memory store with independently named disks.
type Fake struct {
	*drive.MemoryStore
	mu    sync.Mutex
	disks map[string]*Fake
}

// New returns an empty fake.
func New() *Fake { return &Fake{MemoryStore: drive.NewMemoryStore()} }

// Disk returns the fake for name, creating it if needed.
func (f *Fake) Disk(name string) *Fake {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.disks == nil {
		f.disks = make(map[string]*Fake)
	}
	if f.disks[name] == nil {
		f.disks[name] = New()
	}
	return f.disks[name]
}

// Reset clears this store and its named disks.
func (f *Fake) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.MemoryStore.Reset()
	for _, d := range f.disks {
		d.Reset()
	}
}

// signingKey signs the URLs of an app that has no DRIVE_SIGNING_KEY, such as one
// whose disks are on S3.
var signingKey = base64.StdEncoding.EncodeToString(make([]byte, 32))

// Isolate replaces configured stores after the caller's configuration. The app
// serves the fake disks, those of a remote driver or with DRIVE_SERVE=false too, so
// the URLs of drive.TemporaryURL and drive.TemporaryUploadURL work in the test with
// origotest's Client.HTTP. It signs them with a key of its own when none is set, and
// drops a BaseURL without a path, such as that of a CDN, where no app serves files.
func Isolate[S any](o origo.Options[S]) (origo.Options[S], *Fake) {
	f := New()
	configure := o.Configure
	o.Configure = func(cfg *origo.Config, env *origo.Env) {
		if configure != nil {
			configure(cfg, env)
		}
		c := origo.Section[drive.Config](cfg)
		c.Store, c.BaseURL, c.DisableServe = f, servedURL(c.BaseURL), false
		if c.SigningKey == "" {
			c.SigningKey = signingKey
		}
		c.Disks = maps.Clone(c.Disks)
		for name, dc := range c.Disks {
			dc.Store, dc.BaseURL, dc.DisableServe = f.Disk(name), servedURL(dc.BaseURL), false
			c.Disks[name] = dc
		}
	}
	return o, f
}

func servedURL(baseURL string) string {
	if u, err := url.Parse(baseURL); err == nil && strings.Trim(u.Path, "/") == "" {
		return ""
	}
	return baseURL
}

// AssertExists requires path to exist.
func AssertExists(t testing.TB, f *Fake, path string) {
	t.Helper()
	if _, err := f.Stat(context.Background(), path); err != nil {
		t.Fatalf("stat %q: %v", path, err)
	}
}

// AssertMissing requires path to be absent.
func AssertMissing(t testing.TB, f *Fake, path string) {
	t.Helper()
	if _, err := f.Stat(context.Background(), path); !errors.Is(err, drive.ErrNotFound) {
		t.Fatalf("stat %q: got %v, want not found", path, err)
	}
}

// AssertContent requires path to contain want.
func AssertContent(t testing.TB, f *Fake, path string, want []byte) {
	t.Helper()
	r, _, err := f.Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("content of %q = %q, want %q", path, got, want)
	}
}

// AssertVisibility requires path to have want visibility.
func AssertVisibility(t testing.TB, f *Fake, path string, want drive.Visibility) {
	t.Helper()
	info, err := f.Stat(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Visibility != want {
		t.Fatalf("visibility of %q = %q, want %q", path, info.Visibility, want)
	}
}

// AssertCount requires exactly want files recursively.
func AssertCount(t testing.TB, f *Fake, want int) {
	t.Helper()
	files, err := f.List(context.Background(), "", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != want {
		t.Fatalf("file count = %d, want %d", len(files), want)
	}
}

// Run checks a store's basic operations and cancellation contract. A store
// whose SetVisibility fails with drive.ErrUnsupported, such as a bucket without
// object ACLs, skips the check of public files.
func Run(t *testing.T, s drive.Store) {
	t.Helper()
	ctx := t.Context()
	for _, p := range []string{"contract/a", "contract/sub/b"} {
		if err := s.Put(ctx, p, bytes.NewBufferString(p), drive.PutOptions{ContentType: "text/plain", Visibility: drive.Private}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Delete(context.Background(), p) })
	}
	r, info, err := s.Open(ctx, "contract/a")
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(r)
	_ = r.Close()
	if err != nil || string(data) != "contract/a" || info.Path != "contract/a" {
		t.Fatalf("open: %q %+v %v", data, info, err)
	}
	if info, err = s.Stat(ctx, "contract/a"); err != nil || info.Size != int64(len("contract/a")) {
		t.Fatalf("stat: %+v %v", info, err)
	}
	for _, tc := range []struct {
		recursive bool
		want      int
	}{{false, 1}, {true, 2}} {
		files, err := s.List(ctx, "contract", tc.recursive)
		if err != nil || len(files) != tc.want {
			t.Fatalf("list recursive=%v: %v %v", tc.recursive, files, err)
		}
	}
	if err := s.SetVisibility(ctx, "contract/a", drive.Public); err == nil {
		info, err = s.Stat(ctx, "contract/a")
		if err != nil || info.Visibility != drive.Public {
			t.Fatalf("visibility: %+v %v", info, err)
		}
	} else if !errors.Is(err, drive.ErrUnsupported) {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, "contract/a"); err != nil {
		t.Fatal(err)
	}
	_, err = s.Stat(ctx, "contract/a")
	if !errors.Is(err, drive.ErrNotFound) || !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing: %v", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.Stat(canceled, "contract/sub/b"); err == nil {
		t.Fatal("canceled stat succeeded")
	}
}
