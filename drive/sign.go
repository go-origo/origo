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
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-origo/origo/internal/channel"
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
	ContentType      string
}

// URLOption configures URL / TemporaryURL calls.
type URLOption func(*URLOptions)

// WithDownloadFilename sets the Content-Disposition attachment filename for a
// temporary download URL.
func WithDownloadFilename(name string) URLOption {
	return func(o *URLOptions) { o.DownloadFilename = name }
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

func computeSignature(key []byte, method, disk, filePath string, expires int64, contentType string, maxBytes int64, download string, vis Visibility, allowedTypes string) string {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte("origo-drive-v1\n"))
	_, _ = mac.Write([]byte(method))
	_, _ = mac.Write([]byte("\n"))
	_, _ = mac.Write([]byte(disk))
	_, _ = mac.Write([]byte("\n"))
	_, _ = mac.Write([]byte(filePath))
	_, _ = mac.Write([]byte("\n"))
	_, _ = mac.Write([]byte(strconv.FormatInt(expires, 10)))
	_, _ = mac.Write([]byte("\n"))
	_, _ = mac.Write([]byte(contentType))
	_, _ = mac.Write([]byte("\n"))
	_, _ = mac.Write([]byte(strconv.FormatInt(maxBytes, 10)))
	_, _ = mac.Write([]byte("\n"))
	_, _ = mac.Write([]byte(download))
	_, _ = mac.Write([]byte("\n"))
	_, _ = mac.Write([]byte(vis))
	_, _ = mac.Write([]byte("\n"))
	_, _ = mac.Write([]byte(allowedTypes))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (st *state) verifySignature(method, disk, filePath string, expires int64, contentType string, maxBytes int64, download string, vis Visibility, allowedTypes, sig string) error {
	if len(st.signingKeys) == 0 {
		return ErrNoSigningKey
	}
	got, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil {
		return ErrInvalidSignature
	}
	for _, key := range st.signingKeys {
		wantStr := computeSignature(key, method, disk, filePath, expires, contentType, maxBytes, download, vis, allowedTypes)
		want, _ := base64.RawURLEncoding.DecodeString(wantStr)
		if hmac.Equal(got, want) {
			return nil
		}
	}
	return ErrInvalidSignature
}

func joinBaseURL(baseURL, p string) (string, error) {
	u, err := url.Parse(baseURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", errors.New("invalid BaseURL")
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/" + p
	u.RawPath = ""
	return u.String(), nil
}

func (st *state) signLocalURL(diskName string, entry diskEntry, method, p string, ttl time.Duration, contentType string, maxBytes int64, download string, vis Visibility, allowed []string, now time.Time) (string, time.Time, error) {
	if len(st.signingKeys) == 0 {
		return "", time.Time{}, fail(ErrNoSigningKey, diskName, "sign", p, "", nil)
	}
	if entry.baseURL == "" {
		return "", time.Time{}, fail(ErrUnsupported, diskName, "sign", p, "BaseURL is required for local signed URLs", nil)
	}
	if ttl <= 0 {
		return "", time.Time{}, fail(ErrInvalidPath, diskName, "sign", p, "ttl must be positive", nil)
	}
	exp := now.UTC().Add(ttl)
	expUnix := exp.Unix()
	raw, err := joinBaseURL(entry.baseURL, p)
	if err != nil {
		return "", time.Time{}, fail(ErrUnsupported, diskName, "sign", p, "invalid BaseURL", nil)
	}
	allowedStr := normalizeAllowedTypes(allowed)
	u, _ := url.Parse(raw)
	q := u.Query()
	if diskName != "" {
		q.Set("disk", diskName)
	}
	q.Set("expires", strconv.FormatInt(expUnix, 10))
	if contentType != "" {
		q.Set("ct", contentType)
	}
	if maxBytes > 0 {
		q.Set("max", strconv.FormatInt(maxBytes, 10))
	}
	if download != "" {
		q.Set("download", download)
	}
	if vis != "" {
		q.Set("vis", string(vis))
	}
	if allowedStr != "" {
		q.Set("types", allowedStr)
	}
	q.Set("sig", computeSignature(st.signingKeys[0], method, diskName, p, expUnix, contentType, maxBytes, download, vis, allowedStr))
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
	if err != nil || base.Scheme == "" || base.Host == "" {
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
	exp, err := strconv.ParseInt(q.Get("expires"), 10, 64)
	if err != nil {
		return fail(ErrInvalidSignature, diskName, "verify", p, "invalid expires", nil)
	}
	ct := q.Get("ct")
	download := q.Get("download")
	vis := Visibility(q.Get("vis"))
	allowedStr := q.Get("types")
	var maxBytes int64
	if rawMax := q.Get("max"); rawMax != "" {
		maxBytes, err = strconv.ParseInt(rawMax, 10, 64)
		if err != nil || maxBytes < 0 {
			return fail(ErrInvalidSignature, diskName, "verify", p, "invalid max bytes", nil)
		}
	}
	m := strings.ToUpper(strings.TrimSpace(method))
	if m == http.MethodHead {
		m = http.MethodGet
	}
	if err := st.verifySignature(m, diskName, p, exp, ct, maxBytes, download, vis, allowedStr, sig); err != nil {
		return fail(err, diskName, "verify", p, "", nil)
	}
	if st.now(ctx).UTC().Unix() > exp {
		return fail(ErrExpiredURL, diskName, "verify", p, "", nil)
	}
	return nil
}

// ServeOptions configures ServeHandler.
type ServeOptions struct {
	// Prefix is the mount path prefix stripped before resolving storage paths
	// (for example "/files/"). Default "/files/".
	Prefix string
	// Disk selects the disk served when a request has no "disk" query parameter.
	// Empty uses the app's default disk.
	Disk string
	// AllowUpload enables signed PUT uploads generated by TemporaryUploadURL.
	AllowUpload bool
	// AllowPublic serves public files on public disks without a signature.
	AllowPublic bool
	// Now overrides the clock used to verify URL expiration. Nil uses Config.Now
	// or the app's clock (origo.Config.Clock / origotest.FreezeTime).
	Now func() time.Time
}

// ServeHandler returns an http.Handler mountable on web.Config.Mounts that
// serves signed GET/HEAD downloads (and optionally public files and signed PUT
// uploads) for app's configured disks.
func ServeHandler(app interface{ AppValue(key any) (any, bool) }, opts ServeOptions) (http.Handler, error) {
	st, err := module.Of(app)
	if err != nil {
		return nil, err
	}
	prefix := opts.Prefix
	if prefix == "" {
		prefix = "/files/"
	}
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	nowFn := opts.Now
	if nowFn == nil && st.rawNow != nil {
		nowFn = st.rawNow
	}
	if nowFn == nil {
		if clk, ok := app.AppValue(channel.ClockKey{}); ok {
			if fn, ok := clk.(func() time.Time); ok && fn != nil {
				nowFn = fn
			}
		}
	}
	if nowFn == nil {
		nowFn = time.Now
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rel := strings.TrimPrefix(r.URL.Path, prefix)
		if rel == r.URL.Path {
			http.NotFound(w, r)
			return
		}
		p, err := cleanPath(rel)
		if err != nil {
			http.Error(w, "invalid path", http.StatusBadRequest)
			return
		}
		q := r.URL.Query()
		diskName := q.Get("disk")
		if diskName == "" {
			diskName = opts.Disk
		}
		entry, ok := st.lookupDisk(diskName)
		if !ok {
			http.NotFound(w, r)
			return
		}
		sig := q.Get("sig")

		switch r.Method {
		case http.MethodGet, http.MethodHead:
			var downloadName, ctOverride string
			signed := sig != ""
			if signed {
				exp, err := strconv.ParseInt(q.Get("expires"), 10, 64)
				if err != nil {
					http.Error(w, "invalid signature", http.StatusForbidden)
					return
				}
				ctOverride = q.Get("ct")
				downloadName = q.Get("download")
				if err := st.verifySignature(http.MethodGet, diskName, p, exp, ctOverride, 0, downloadName, Visibility(q.Get("vis")), q.Get("types"), sig); err != nil {
					http.Error(w, "invalid signature", http.StatusForbidden)
					return
				}
				if nowFn().UTC().Unix() > exp {
					http.Error(w, "url expired", http.StatusForbidden)
					return
				}
			} else if !opts.AllowPublic || entry.visibility != Public {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}

			rc, info, err := entry.store.Open(r.Context(), p)
			if err != nil {
				if errors.Is(err, ErrNotFound) {
					http.NotFound(w, r)
					return
				}
				http.Error(w, "internal error", http.StatusInternalServerError)
				return
			}
			defer func() { _ = rc.Close() }()

			if !signed && info.Visibility != Public {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}

			ct := info.ContentType
			if ctOverride != "" {
				ct = ctOverride
			}
			if ct == "" {
				ct = "application/octet-stream"
			}
			w.Header().Set("Content-Type", ct)
			w.Header().Set("X-Content-Type-Options", "nosniff")
			if signed {
				w.Header().Set("Cache-Control", "private, no-store")
			}
			if downloadName != "" {
				safe := path.Base(strings.ReplaceAll(downloadName, `\`, "/"))
				if safe != "" && safe != "." && safe != ".." && !strings.ContainsAny(safe, "\"\r\n") {
					w.Header().Set("Content-Disposition", `attachment; filename="`+safe+`"`)
				}
			}
			if info.Size >= 0 {
				w.Header().Set("Content-Length", strconv.FormatInt(info.Size, 10))
			}
			w.WriteHeader(http.StatusOK)
			if r.Method == http.MethodGet {
				_, _ = io.Copy(w, rc)
			}

		case http.MethodPut:
			if !opts.AllowUpload || sig == "" {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			exp, err := strconv.ParseInt(q.Get("expires"), 10, 64)
			if err != nil {
				http.Error(w, "invalid signature", http.StatusForbidden)
				return
			}
			ct := q.Get("ct")
			vis := Visibility(q.Get("vis"))
			allowedStr := q.Get("types")
			var maxBytes int64
			if rawMax := q.Get("max"); rawMax != "" {
				maxBytes, err = strconv.ParseInt(rawMax, 10, 64)
				if err != nil || maxBytes < 0 {
					http.Error(w, "invalid signature", http.StatusForbidden)
					return
				}
			}
			if err := st.verifySignature(http.MethodPut, diskName, p, exp, ct, maxBytes, "", vis, allowedStr, sig); err != nil {
				http.Error(w, "invalid signature", http.StatusForbidden)
				return
			}
			if nowFn().UTC().Unix() > exp {
				http.Error(w, "url expired", http.StatusForbidden)
				return
			}
			if ct != "" {
				reqCT := r.Header.Get("Content-Type")
				if !mimeAllowed(reqCT, []string{ct}) {
					http.Error(w, "unsupported media type", http.StatusUnsupportedMediaType)
					return
				}
			}
			effectiveMax := maxBytes
			if effectiveMax == 0 || (st.maxFileBytes > 0 && effectiveMax > st.maxFileBytes) {
				effectiveMax = st.maxFileBytes
			}
			if vis == "" {
				vis = entry.visibility
			}
			err = st.putEntry(r.Context(), diskName, entry, p, r.Body, PutOptions{
				ContentType:  ct,
				Visibility:   vis,
				MaxBytes:     effectiveMax,
				AllowedTypes: splitAllowedTypes(allowedStr),
			})
			if err != nil {
				switch {
				case errors.Is(err, ErrFileTooLarge):
					http.Error(w, "file too large", http.StatusRequestEntityTooLarge)
				case errors.Is(err, ErrDisallowedType):
					http.Error(w, "unsupported media type", http.StatusUnsupportedMediaType)
				default:
					http.Error(w, "upload failed", http.StatusInternalServerError)
				}
				return
			}
			w.WriteHeader(http.StatusNoContent)

		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	}), nil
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
