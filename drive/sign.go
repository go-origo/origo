package drive

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// SignedUpload describes a temporary direct-upload URL returned by TemporaryUploadURL.
type SignedUpload struct {
	URL       string            `json:"url"`
	Method    string            `json:"method"`
	Headers   map[string]string `json:"headers,omitempty"`
	ExpiresAt time.Time         `json:"expires_at"`
}

// Signer is an optional interface implemented by cloud drivers (such as S3 or
// GCS) that generate native presigned download and upload URLs.
type Signer interface {
	TemporaryURL(ctx context.Context, path string, ttl time.Duration, opts URLOptions) (string, error)
	TemporaryUploadURL(ctx context.Context, path string, ttl time.Duration, opts PutOptions) (SignedUpload, error)
}

// URLOptions configures URL / TemporaryURL generation.
type URLOptions struct {
	DownloadFilename string
	InlineFilename   string
	ContentType      string
}

// URLOption configures URL / TemporaryURL calls.
type URLOption func(*URLOptions)

// WithDownloadFilename makes the browser download the file of a temporary URL,
// as name.
func WithDownloadFilename(name string) URLOption {
	return func(o *URLOptions) { o.DownloadFilename, o.InlineFilename = name, "" }
}

// WithInlineFilename makes the browser show the file of a temporary URL, and
// suggest name when the user saves it. The app still sends HTML, SVG and XML from
// its own disks as downloads, called name.
func WithInlineFilename(name string) URLOption {
	return func(o *URLOptions) { o.InlineFilename, o.DownloadFilename = name, "" }
}

// WithResponseContentType overrides the Content-Type header served for a
// temporary download URL.
func WithResponseContentType(ct string) URLOption {
	return func(o *URLOptions) { o.ContentType = ct }
}

func decodeSigningKey(raw string) ([]byte, error) {
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(raw))
	if err != nil {
		b, err = base64.RawStdEncoding.DecodeString(strings.TrimSpace(raw))
	}
	if err != nil || len(b) != 32 {
		return nil, errors.New("must be a base64-encoded 32-byte key")
	}
	return b, nil
}

func normalizeAllowedTypes(allowed []string) string {
	var clean []string
	for _, raw := range allowed {
		s := strings.ToLower(strings.TrimSpace(raw))
		if s != "" {
			clean = append(clean, s)
		}
	}
	if len(clean) == 0 {
		return ""
	}
	slices.Sort(clean)
	clean = slices.Compact(clean)
	return strings.Join(clean, ",")
}

func splitAllowedTypes(raw string) []string {
	if raw == "" {
		return nil
	}
	var out []string
	for part := range strings.SplitSeq(raw, ",") {
		s := strings.ToLower(strings.TrimSpace(part))
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

// grant is what a local signed URL allows: one method on one file of one disk
// until it expires, with the headers and limits that go with it.
type grant struct {
	method, disk, path string
	expires            int64
	contentType        string
	maxBytes           int64
	download, inline   string
	vis                Visibility
	types              string
}

// parseGrant reads the grant the query q of a signed URL claims. It reports false
// when q holds a value no signed URL has.
func parseGrant(method, disk, p string, q url.Values) (grant, bool) {
	g := grant{
		method: method, disk: disk, path: p,
		contentType: q.Get("ct"), download: q.Get("download"), inline: q.Get("inline"),
		vis: Visibility(q.Get("vis")), types: q.Get("types"),
	}
	var err error
	if g.expires, err = strconv.ParseInt(q.Get("expires"), 10, 64); err != nil {
		return grant{}, false
	}
	if raw := q.Get("max"); raw != "" {
		if g.maxBytes, err = strconv.ParseInt(raw, 10, 64); err != nil || g.maxBytes < 0 {
			return grant{}, false
		}
	}
	return g, g.clean()
}

// clean reports whether no value holds a control character: a line break would
// let one value pass for another in the signed text.
func (g grant) clean() bool {
	return !strings.ContainsFunc(g.contentType+g.download+g.inline+string(g.vis)+g.types, func(r rune) bool {
		return r < 0x20 || r == 0x7f
	})
}

func (g grant) query() url.Values {
	q := url.Values{"expires": {strconv.FormatInt(g.expires, 10)}}
	if g.maxBytes > 0 {
		q.Set("max", strconv.FormatInt(g.maxBytes, 10))
	}
	for k, v := range map[string]string{
		"disk": g.disk, "ct": g.contentType, "download": g.download, "inline": g.inline, "vis": string(g.vis), "types": g.types,
	} {
		if v != "" {
			q.Set(k, v)
		}
	}
	return q
}

func (g grant) sign(key []byte) []byte {
	lines := []string{
		"origo-drive-v1", g.method, g.disk, g.path, strconv.FormatInt(g.expires, 10), g.contentType,
		strconv.FormatInt(g.maxBytes, 10), g.download, string(g.vis), g.types,
	}
	if g.inline != "" {
		lines = append(lines, g.inline)
	}
	mac := hmac.New(sha256.New, key)
	_, _ = io.WriteString(mac, strings.Join(lines, "\n"))
	return mac.Sum(nil)
}

// verify checks sig, the signature of a URL that claims g, and then its expiry.
func (st *state) verify(g grant, sig string, now time.Time) error {
	if len(st.signingKeys) == 0 {
		return ErrNoSigningKey
	}
	got, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil {
		return ErrInvalidSignature
	}
	if !slices.ContainsFunc(st.signingKeys, func(key []byte) bool { return hmac.Equal(got, g.sign(key)) }) {
		return ErrInvalidSignature
	}
	if now.UTC().Unix() > g.expires {
		return ErrExpiredURL
	}
	return nil
}

func joinBaseURL(baseURL, p string) (string, error) {
	u, err := url.Parse(baseURL)
	if err != nil || (u.Scheme == "" || u.Host == "") && baseURL != defaultBaseURL {
		return "", errors.New("invalid BaseURL")
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/" + p
	u.RawPath = ""
	return u.String(), nil
}

// signLocalURL signs g, whose expiry it sets to ttl from now.
func (st *state) signLocalURL(entry diskEntry, g grant, ttl time.Duration, now time.Time) (string, time.Time, error) {
	if len(st.signingKeys) == 0 {
		return "", time.Time{}, fail(ErrNoSigningKey, g.disk, "sign", g.path, "", nil)
	}
	if entry.baseURL == "" {
		return "", time.Time{}, fail(ErrUnsupported, g.disk, "sign", g.path, "BaseURL is required for local signed URLs", nil)
	}
	if err := st.servable(entry, g.disk, "sign", g.path); err != nil {
		return "", time.Time{}, err
	}
	if !g.clean() {
		return "", time.Time{}, fail(ErrInvalidPath, g.disk, "sign", g.path, "content types and filenames must not contain control characters", nil)
	}
	raw, err := joinBaseURL(entry.baseURL, g.path)
	if err != nil {
		return "", time.Time{}, fail(ErrUnsupported, g.disk, "sign", g.path, "invalid BaseURL", nil)
	}
	exp := now.UTC().Add(ttl)
	g.expires = exp.Unix()
	u, _ := url.Parse(raw)
	q := g.query()
	q.Set("sig", base64.RawURLEncoding.EncodeToString(g.sign(st.signingKeys[0])))
	u.RawQuery = q.Encode()
	return u.String(), exp, nil
}

// VerifyURL validates a local HMAC-signed URL for method ("GET" or "PUT")
// against the app's configured signing keys and clock. It returns
// ErrNoSigningKey, ErrInvalidSignature, ErrExpiredURL, ErrUnknownDisk, or
// ErrInvalidPath on failure.
func VerifyURL(ctx context.Context, method, rawURL string) error {
	st, err := module.From(ctx)
	if err != nil {
		return err
	}
	if len(st.signingKeys) == 0 {
		return fail(ErrNoSigningKey, "", "verify", "", "", nil)
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return fail(ErrInvalidSignature, "", "verify", "", "malformed URL", nil)
	}
	q := u.Query()
	diskName := q.Get("disk")
	entry, ok := st.lookupDisk(diskName)
	if !ok {
		return fail(ErrUnknownDisk, diskName, "verify", "", "", nil)
	}
	base, err := url.Parse(entry.baseURL)
	if err != nil || entry.baseURL == "" {
		return fail(ErrUnsupported, diskName, "verify", "", "disk has no BaseURL", nil)
	}
	if !strings.EqualFold(u.Scheme, base.Scheme) || !strings.EqualFold(u.Host, base.Host) {
		return fail(ErrInvalidSignature, diskName, "verify", "", "URL origin does not match disk BaseURL", nil)
	}
	prefix := strings.TrimRight(base.Path, "/") + "/"
	rel := strings.TrimPrefix(u.Path, prefix)
	if rel == u.Path {
		return fail(ErrInvalidSignature, diskName, "verify", "", "path does not match disk BaseURL", nil)
	}
	p, err := cleanPath(rel)
	if err != nil {
		return err
	}
	sig := q.Get("sig")
	if sig == "" {
		return fail(ErrInvalidSignature, diskName, "verify", p, "missing signature", nil)
	}
	m := strings.ToUpper(strings.TrimSpace(method))
	if m == http.MethodHead {
		m = http.MethodGet
	}
	g, ok := parseGrant(m, diskName, p, q)
	if !ok {
		return fail(ErrInvalidSignature, diskName, "verify", p, "invalid query", nil)
	}
	if err := st.verify(g, sig, st.now(ctx)); err != nil {
		return fail(err, diskName, "verify", p, "", nil)
	}
	return nil
}

// PutUpload stores a multipart uploaded file on the default disk under dir with
// a collision-free random filename, sniffing the real MIME type and enforcing
// size and allowed-type limits.
func PutUpload(ctx context.Context, dir string, fh *multipart.FileHeader, opts ...PutOption) (string, error) {
	return (DiskRef{}).PutUpload(ctx, dir, fh, opts...)
}

// PutUpload stores a multipart uploaded file on d under dir with a random
// filename, sniffing the real MIME type and enforcing size and allowed-type
// limits.
func (d DiskRef) PutUpload(ctx context.Context, dir string, fh *multipart.FileHeader, opts ...PutOption) (string, error) {
	if fh == nil {
		return "", fail(ErrInvalidPath, d.name, "upload", "", "file header is nil", nil)
	}
	f, err := fh.Open()
	if err != nil {
		return "", fail(nil, d.name, "upload", "", "open uploaded file", err)
	}
	defer func() { _ = f.Close() }()
	return d.PutFile(ctx, dir, fh.Filename, f, opts...)
}
