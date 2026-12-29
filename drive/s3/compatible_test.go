package s3

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/drive"
	"github.com/go-origo/origo/drive/drivetest"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
)

// clearAWSEnv keeps the machine's AWS configuration out of a test.
func clearAWSEnv(t *testing.T) {
	t.Helper()
	for _, entry := range os.Environ() {
		if name, _, _ := strings.Cut(entry, "="); strings.HasPrefix(name, "AWS_") {
			t.Setenv(name, "") // restores it after the test
			_ = os.Unsetenv(name)
		}
	}
	none := filepath.Join(t.TempDir(), "none")
	t.Setenv("AWS_CONFIG_FILE", none)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", none)
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
}

// server is an S3 service that refuses a request whose signature does not match
// what arrived, and records the others.
type server struct {
	*httptest.Server
	t        *testing.T
	mu       sync.Mutex
	requests []*http.Request
	objects  map[string][]byte
}

func newServer(t *testing.T) *server {
	s := &server{t: t, objects: map[string][]byte{}}
	s.Server = httptest.NewServer(s)
	t.Cleanup(s.Close)
	return s
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		s.t.Error(err)
	}
	if !validSignature(r.Context(), s.t, r) {
		http.Error(w, "SignatureDoesNotMatch", http.StatusForbidden)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, r)
	key, q := r.URL.Path, r.URL.Query()
	switch {
	case r.Method == http.MethodPost && q.Has("uploads"):
		_, _ = io.WriteString(w, "<InitiateMultipartUploadResult><UploadId>id</UploadId></InitiateMultipartUploadResult>")
	case r.Method == http.MethodPost:
		_, _ = io.WriteString(w, "<CompleteMultipartUploadResult></CompleteMultipartUploadResult>")
	case r.Method == http.MethodPut && q.Has("partNumber"):
		w.Header().Set("ETag", `"part"`)
		s.objects[key] = append(s.objects[key], body...)
	case r.Method == http.MethodPut:
		s.objects[key] = body
	case r.Method == http.MethodGet:
		_, _ = w.Write(s.objects[key])
	case r.Method == http.MethodDelete:
		w.WriteHeader(http.StatusNoContent)
	}
}

func signedHeaders(r *http.Request) []string {
	list := r.URL.Query().Get("X-Amz-SignedHeaders")
	if _, after, ok := strings.Cut(r.Header.Get("Authorization"), "SignedHeaders="); ok {
		list, _, _ = strings.Cut(after, ",")
	}
	return strings.Split(list, ";")
}

// scopeRegion returns the region of the credential scope: key/date/region/s3/aws4_request.
func scopeRegion(r *http.Request) string {
	scope := r.URL.Query().Get("X-Amz-Credential")
	if _, after, ok := strings.Cut(r.Header.Get("Authorization"), "Credential="); ok {
		scope = after
	}
	if parts := strings.Split(scope, "/"); len(parts) >= 5 {
		return parts[2]
	}
	return ""
}

// validSignature signs the headers r says it signed again, with the values that
// arrived, as a service does.
func validSignature(ctx context.Context, t *testing.T, r *http.Request) bool {
	t.Helper()
	target := &url.URL{Scheme: "http", Host: r.Host, Path: r.URL.Path, RawPath: r.URL.RawPath}
	q := r.URL.Query()
	signature := q.Get("X-Amz-Signature")
	date := r.Header.Get("X-Amz-Date")
	if signature != "" {
		date = q.Get("X-Amz-Date")
		for _, name := range []string{"Signature", "Date", "Credential", "Algorithm", "SignedHeaders", "Security-Token"} {
			q.Del("X-Amz-" + name)
		}
	}
	target.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, r.Method, target.String(), nil)
	if err != nil {
		t.Error(err)
		return false
	}
	for _, name := range signedHeaders(r) {
		switch name {
		case "host":
		case "content-length":
			req.ContentLength = r.ContentLength
		default:
			req.Header[http.CanonicalHeaderKey(name)] = r.Header.Values(name)
		}
	}
	at, err := time.Parse("20060102T150405Z", date)
	if err != nil {
		t.Error(err)
		return false
	}
	creds := aws.Credentials{AccessKeyID: testAK, SecretAccessKey: testSK}
	signer := v4.NewSigner(func(o *v4.SignerOptions) { o.DisableURIPathEscaping = true })
	if signature != "" {
		signed, _, err := signer.PresignHTTP(ctx, creds, req, "UNSIGNED-PAYLOAD", "s3", scopeRegion(r), at)
		if err != nil {
			t.Error(err)
			return false
		}
		u, err := url.Parse(signed)
		return err == nil && u.Query().Get("X-Amz-Signature") == signature
	}
	err = signer.SignHTTP(ctx, creds, req, r.Header.Get("X-Amz-Content-Sha256"), "s3", scopeRegion(r), at)
	if err != nil {
		t.Error(err)
		return false
	}
	return req.Header.Get("Authorization") == r.Header.Get("Authorization")
}

// proxy sends every request to s, whatever its host, after rewriting
// Accept-Encoding as some proxies do.
func (s *server) proxy(o *awss3.Options) {
	o.HTTPClient = &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Accept-Encoding") != "identity" {
			s.t.Errorf("%s sent with Accept-Encoding %q", r.Method, r.Header.Get("Accept-Encoding"))
		}
		out := r.Clone(r.Context())
		out.Host = r.URL.Host
		out.URL.Scheme = "http"
		out.URL.Host = s.Listener.Addr().String()
		out.Header.Set("Accept-Encoding", "gzip, br")
		return http.DefaultTransport.RoundTrip(out)
	})}
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Each service is reached from its endpoint alone, with any source of the keys.
func TestServices(t *testing.T) {
	services := map[string]struct {
		query, host, path, region string
	}{
		"R2":          {"endpoint=https://acct.r2.cloudflarestorage.com", "uploads.acct.r2.cloudflarestorage.com", "/", "auto"},
		"R2 EU":       {"endpoint=https://acct.eu.r2.cloudflarestorage.com", "uploads.acct.eu.r2.cloudflarestorage.com", "/", "auto"},
		"B2":          {"endpoint=https://s3.us-west-004.backblazeb2.com", "uploads.s3.us-west-004.backblazeb2.com", "/", "us-west-004"},
		"Spaces":      {"endpoint=https://nyc3.digitaloceanspaces.com", "uploads.nyc3.digitaloceanspaces.com", "/", "us-east-1"},
		"Tigris":      {"endpoint=https://t3.storage.dev&region=auto", "uploads.t3.storage.dev", "/", "auto"},
		"IDrive e2":   {"endpoint=https://s3.us-west-1.idrivee2.com", "uploads.s3.us-west-1.idrivee2.com", "/", "us-west-1"},
		"MinIO":       {"endpoint=http://minio:9000", "minio:9000", "/uploads/", "us-east-1"},
		"MinIO local": {"endpoint=http://127.0.0.1:9000", "127.0.0.1:9000", "/uploads/", "us-east-1"},
	}
	keys := map[string]string{"AWS_ACCESS_KEY_ID": testAK, "AWS_SECRET_ACCESS_KEY": testSK}
	for name, tc := range services {
		for _, source := range []string{"URL", "variables", "SDK chain"} {
			t.Run(name+"/"+source, func(t *testing.T) {
				clearAWSEnv(t)
				rawURL, vars := "s3://uploads?"+tc.query, map[string]string(nil)
				switch source {
				case "URL":
					rawURL = "s3://" + testAK + ":" + testSK + "@uploads?" + tc.query
				case "variables":
					vars = keys
				default:
					for k, v := range keys {
						t.Setenv(k, v)
					}
				}
				s := newServer(t)
				store, err := open(rawURL, vars, s.proxy)
				if err != nil {
					t.Fatal(err)
				}
				put := func(p string, size int) {
					t.Helper()
					data := bytes.Repeat([]byte("x"), size)
					if err := store.Put(t.Context(), p, bytes.NewReader(data), drive.PutOptions{ContentType: "text/plain"}); err != nil {
						t.Fatal(err)
					}
					if got := s.objects[tc.path+p]; !bytes.Equal(got, data) {
						t.Fatalf("stored %d bytes of %s, want %d", len(got), p, size)
					}
				}
				put("small", 5)
				put("multipart", int(DefaultPartSize)+1)
				r, _, err := store.Open(t.Context(), "small")
				if err != nil {
					t.Fatal(err)
				}
				data, err := io.ReadAll(r)
				_ = r.Close()
				if err != nil || string(data) != "xxxxx" {
					t.Fatalf("Open = %q, %v", data, err)
				}
				if err := store.Delete(t.Context(), "small"); err != nil {
					t.Fatal(err)
				}
				up, err := store.(drive.Signer).TemporaryUploadURL(t.Context(), "signed", time.Minute, drive.PutOptions{ContentType: "text/plain"})
				if err != nil {
					t.Fatal(err)
				}
				s.upload(t, up, "uploaded")
				if got := s.objects[tc.path+"signed"]; string(got) != "uploaded" {
					t.Errorf("signed upload stored %q", got)
				}

				if len(s.requests) != 8 {
					t.Errorf("%d requests, want 8", len(s.requests))
				}
				for _, r := range s.requests {
					at := r.Method + " " + r.Host + r.URL.String()
					if r.Host != tc.host || !strings.HasPrefix(r.URL.Path, tc.path) {
						t.Errorf("%s: want host %s and path %s", at, tc.host, tc.path)
					}
					if got := scopeRegion(r); got != tc.region {
						t.Errorf("%s: region %q, want %q", at, got, tc.region)
					}
					if slices.Contains(signedHeaders(r), "accept-encoding") {
						t.Errorf("%s: Accept-Encoding is signed", at)
					}
					for h := range r.Header {
						if h = strings.ToLower(h); strings.Contains(h, "checksum") || h == "x-amz-trailer" {
							t.Errorf("%s: sends %s", at, h)
						}
					}
					if strings.Contains(strings.ToLower(r.URL.RawQuery), "checksum") {
						t.Errorf("%s: checksum in the query", at)
					}
				}
			})
		}
	}
}

func (s *server) upload(t *testing.T, up drive.SignedUpload, body string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), up.Method, up.URL, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Host, req.URL.Scheme, req.URL.Host = req.URL.Host, "http", s.Listener.Addr().String()
	for k, v := range up.Headers {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Errorf("signed upload = %s", res.Status)
	}
}

// AWS keeps the SDK's defaults: checksums on, its own hosts.
func TestAWSKeepsDefaults(t *testing.T) {
	clearAWSEnv(t)
	store, err := open("s3://uploads?region=eu-central-1", map[string]string{"AWS_ACCESS_KEY_ID": testAK, "AWS_SECRET_ACCESS_KEY": testSK})
	if err != nil {
		t.Fatal(err)
	}
	o := store.(*Store).client.(*awss3.Client).Options()
	if o.RequestChecksumCalculation != aws.RequestChecksumCalculationWhenSupported || o.BaseEndpoint != nil || o.UsePathStyle || len(o.APIOptions) != 0 {
		t.Errorf("checksums %v, endpoint %v, path style %v, %d API options", o.RequestChecksumCalculation, o.BaseEndpoint, o.UsePathStyle, len(o.APIOptions))
	}
}

func TestPrecedence(t *testing.T) {
	const (
		aws1  = "s3://uploads"
		b2    = "s3://uploads?endpoint=https://s3.us-west-004.backblazeb2.com"
		minio = "s3://uploads?endpoint=http://minio:9000"
		corp  = "s3://uploads?endpoint=http://s3.my-corp.example.com"
	)
	keys := map[string]string{"AWS_ACCESS_KEY_ID": "var", "AWS_SECRET_ACCESS_KEY": "s/e+c", "AWS_SESSION_TOKEN": "tok"}
	with := func(extra ...string) map[string]string {
		vars := maps.Clone(keys)
		for i := 0; i < len(extra); i += 2 {
			vars[extra[i]] = extra[i+1]
		}
		return vars
	}
	for name, tc := range map[string]struct {
		url    string
		vars   map[string]string
		region string // "" is an error
		key    string
		path   bool
	}{
		"URL region":                         {aws1 + "?region=a-1", with("AWS_REGION", "b-1"), "a-1", "var", false},
		"AWS_REGION first":                   {aws1, with("AWS_REGION", "b-1", "AWS_DEFAULT_REGION", "c-1"), "b-1", "var", false},
		"AWS_DEFAULT_REGION":                 {aws1, with("AWS_DEFAULT_REGION", "c-1"), "c-1", "var", false},
		"no region on AWS":                   {aws1, with(), "", "", false},
		"URL region before the endpoint's":   {b2 + "&region=a-1", with(), "a-1", "var", false},
		"endpoint's region before variables": {b2, with("AWS_REGION", "b-1"), "us-west-004", "var", false},
		"variables before another host":      {corp, with("AWS_REGION", "b-1"), "b-1", "var", false},
		"variables before the fallback":      {minio, with("AWS_DEFAULT_REGION", "c-1"), "c-1", "var", true},
		"fallback":                           {minio, with(), "us-east-1", "var", true},
		"URL keys before variables":          {"s3://url:secret@uploads?endpoint=http://minio:9000", with(), "us-east-1", "url", true},
		"path_style off":                     {minio + "&path_style=false", with(), "us-east-1", "var", false},
		"path_style on":                      {b2 + "&path_style=true", with(), "us-west-004", "var", true},
		"half a pair of keys":                {minio, map[string]string{"AWS_ACCESS_KEY_ID": "var"}, "", "", false},
		"other half of the pair":             {minio, map[string]string{"AWS_SECRET_ACCESS_KEY": testSK}, "", "", false},
	} {
		t.Run(name, func(t *testing.T) {
			clearAWSEnv(t)
			store, err := open(tc.url, tc.vars)
			if tc.region == "" {
				if err == nil || strings.Contains(err.Error(), testSK) || strings.Contains(err.Error(), "uploads") {
					t.Errorf("open = %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			o := store.(*Store).client.(*awss3.Client).Options()
			creds, err := o.Credentials.Retrieve(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if o.Region != tc.region || creds.AccessKeyID != tc.key || o.UsePathStyle != tc.path {
				t.Errorf("region %q, key %q, path style %v", o.Region, creds.AccessKeyID, o.UsePathStyle)
			}
			want := aws.Credentials{AccessKeyID: "url", SecretAccessKey: "secret"}
			if tc.key == "var" {
				want = aws.Credentials{AccessKeyID: "var", SecretAccessKey: "s/e+c", SessionToken: "tok"}
			}
			if creds.SecretAccessKey != want.SecretAccessKey || creds.SessionToken != want.SessionToken {
				t.Error("the secret or the token comes from another source than the key")
			}
		})
	}
}

// The region of the AWS profile comes before the fallback of an endpoint.
func TestProfileRegion(t *testing.T) {
	clearAWSEnv(t)
	config := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(config, []byte("[default]\nregion = garage-eu\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_CONFIG_FILE", config)
	for rawURL, want := range map[string]string{
		"s3://uploads": "garage-eu",
		"s3://uploads?endpoint=http://storage.example.com":                               "garage-eu",
		"s3://" + testAK + ":" + testSK + "@uploads?endpoint=http://storage.example.com": "garage-eu",
		"s3://uploads?endpoint=https://s3.us-west-004.backblazeb2.com":                   "us-west-004",
	} {
		store, err := open(rawURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := store.(*Store).client.(*awss3.Client).Options().Region; got != want {
			t.Errorf("%s: region %q, want %q", strings.TrimPrefix(rawURL, "s3://"), got, want)
		}
	}
}

// A failure says why in the log, without the endpoint or a key.
func TestRequestErrors(t *testing.T) {
	respond := func(status int, body string) roundTripper {
		return func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/xml"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
		}
	}
	failing := func(err error) roundTripper {
		return func(*http.Request) (*http.Response, error) { return nil, err }
	}
	closed := httptest.NewServer(nil)
	closed.Close()
	keys := map[string]string{"AWS_ACCESS_KEY_ID": testAK, "AWS_SECRET_ACCESS_KEY": testSK}
	for name, tc := range map[string]struct {
		vars   map[string]string
		client http.RoundTripper
		want   string
	}{
		"wrong key":   {keys, respond(403, "<Error><Code>SignatureDoesNotMatch</Code><Message>"+testHost+"</Message></Error>"), "SignatureDoesNotMatch (403)"},
		"down":        {keys, respond(503, "<Error><Code>SlowDown</Code></Error>"), "SlowDown (503)"},
		"not S3":      {keys, respond(502, "<html>"+testHost+"</html>"), "(502)"},
		"odd code":    {keys, respond(400, "<Error><Code>x "+testHost+"</Code></Error>"), "unexpected response (400)"},
		"no keys":     {nil, respond(200, ""), "no usable AWS credentials: set AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY"},
		"refused":     {keys, http.DefaultTransport, "cannot reach the service"},
		"no DNS name": {keys, failing(&net.DNSError{Err: "no such host", Name: testHost, IsNotFound: true}), "path_style=true"},
		"timeout":     {keys, failing(context.DeadlineExceeded), "timed out"},
		"canceled":    {keys, failing(context.Canceled), "canceled"},
	} {
		t.Run(name, func(t *testing.T) {
			clearAWSEnv(t)
			store, err := open("s3://uploads?endpoint="+closed.URL, tc.vars, func(o *awss3.Options) {
				o.HTTPClient = &http.Client{Transport: tc.client}
				o.RetryMaxAttempts = 1
			})
			if err != nil {
				t.Fatal(err)
			}
			_, statErr := store.Stat(t.Context(), "a.txt")
			_, listErr := store.List(t.Context(), "", true)
			for op, err := range map[string]error{
				"put":    store.Put(t.Context(), "a.txt", strings.NewReader("a"), drive.PutOptions{}),
				"delete": store.Delete(t.Context(), "a.txt"),
				"stat":   statErr,
				"list":   listErr,
			} {
				if err == nil {
					t.Errorf("%s succeeded", op)
					continue
				}
				got := err.Error()
				// A HEAD response has no body to take the code from.
				if op != "stat" && !strings.Contains(got, tc.want) {
					t.Errorf("%s: %q, want %q", op, got, tc.want)
				}
				for _, secret := range []string{testAK, testSK, testHost, "127.0.0.1", "http:", "uploads"} {
					if strings.Contains(got, secret) {
						t.Errorf("%s: %q shows %q", op, got, secret)
					}
				}
			}
		})
	}
}

// A 404 of the EC2 metadata service, on a machine without a role, is not a
// missing file.
func TestNoRoleIsNotMissingFile(t *testing.T) {
	clearAWSEnv(t)
	metadata := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(metadata.Close)
	t.Setenv("AWS_EC2_METADATA_DISABLED", "false")
	t.Setenv("AWS_EC2_METADATA_SERVICE_ENDPOINT", metadata.URL)
	store, err := open("s3://uploads?endpoint=http://minio:9000", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(t.Context(), "a.txt"); err == nil || !strings.Contains(err.Error(), "no usable AWS credentials") {
		t.Errorf("Delete = %v", err)
	}
	if _, err := store.Stat(t.Context(), "a.txt"); err == nil || errors.Is(err, drive.ErrNotFound) {
		t.Errorf("Stat = %v", err)
	}
}

// Driver.Open, outside an app, reads the variables of the process.
func TestDriverOpenReadsProcess(t *testing.T) {
	clearAWSEnv(t)
	t.Setenv("AWS_REGION", "b-1")
	t.Setenv("AWS_ACCESS_KEY_ID", testAK)
	if _, err := Driver.Open("s3://uploads?endpoint=http://minio:9000"); err == nil {
		t.Error("half a pair of keys accepted")
	}
	t.Setenv("AWS_SECRET_ACCESS_KEY", testSK)
	store, err := Driver.Open("s3://uploads?endpoint=http://minio:9000")
	if err != nil {
		t.Fatal(err)
	}
	if o := store.(*Store).client.(*awss3.Client).Options(); o.Region != "b-1" {
		t.Errorf("region = %q", o.Region)
	}
}

// storeAvatar is a raw handler, since commands do not read multipart forms.
func storeAvatar(w http.ResponseWriter, r *http.Request) {
	_, avatar, err := r.FormFile("avatar")
	if err != nil {
		http.Error(w, "avatar is required", http.StatusBadRequest)
		return
	}
	path, err := drive.PutUpload(r.Context(), "avatars", avatar)
	if err != nil {
		http.Error(w, "upload failed", http.StatusInternalServerError)
		return
	}
	_, _ = io.WriteString(w, path)
}

// bootstrapOptions is the bootstrap of an app: the driver is its only line of
// setup, and .env decides where the files are.
func bootstrapOptions(env *origo.Env) origo.Options[core.App] {
	return origo.Options[core.App]{
		Env:    env,
		Config: origo.Config{Channels: []core.Channel{web.New(web.Config{})}},
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[drive.Config](cfg).Drivers = []drive.Driver{Driver}
		},
		Register: func(a *core.App) {
			a.HTTP("POST /avatar").Handler(http.HandlerFunc(storeAvatar))
		},
	}
}

func postAvatar(t *testing.T, o origo.Options[core.App]) string {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, err := form.CreateFormFile("avatar", "me.png")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = part.Write([]byte("png"))
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	res := origotest.New(t, o).HTTP("POST /avatar", origotest.Body(body.Bytes()), origotest.ContentType(form.FormDataContentType())).OK()
	path := string(res.Body)
	if !strings.HasPrefix(path, "avatars/") || !strings.HasSuffix(path, ".png") {
		t.Fatalf("path = %q", path)
	}
	return path
}

func readDotEnv(t *testing.T, lines ...string) *origo.Env {
	t.Helper()
	file := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(file, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	return origo.ReadEnvFile(file)
}

// The same command stores on disk, in a bucket and in the fake: only .env changes.
func TestAppSwitchesWithDotEnv(t *testing.T) {
	clearAWSEnv(t)
	s := newServer(t)
	production := []string{
		"DRIVE_DRIVER=s3",
		"DRIVE_URL=s3://uploads?endpoint=" + s.URL,
		"AWS_ACCESS_KEY_ID=" + testAK,
		"AWS_SECRET_ACCESS_KEY=" + testSK,
	}

	t.Run("local", func(t *testing.T) {
		t.Chdir(t.TempDir())
		path := postAvatar(t, bootstrapOptions(readDotEnv(t, "DRIVE_DRIVER=local")))
		if data, err := os.ReadFile(filepath.Join("storage/app/private", filepath.FromSlash(path))); err != nil || string(data) != "png" {
			t.Errorf("file = %q, %v", data, err)
		}
	})
	t.Run("bucket", func(t *testing.T) {
		o := bootstrapOptions(readDotEnv(t, production...))
		app, err := origo.New(o)
		if err != nil {
			t.Fatal(err)
		}
		if err := app.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(s.requests) != 0 {
			t.Errorf("starting the app sent %d requests", len(s.requests))
		}
		path := postAvatar(t, o)
		if got := s.objects["/uploads/"+path]; string(got) != "png" {
			t.Errorf("object = %q, have %v", got, slices.Collect(maps.Keys(s.objects)))
		}
	})
	t.Run("fake", func(t *testing.T) {
		o, files := drivetest.Isolate(bootstrapOptions(readDotEnv(t, production...)))
		path := postAvatar(t, o)
		drivetest.AssertContent(t, files, path, []byte("png"))
		drivetest.AssertCount(t, files, 1)
	})
	t.Run("checks", func(t *testing.T) {
		for command, want := range map[string][]string{
			"env:check":    {"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_DEFAULT_REGION"},
			"deploy:check": {"DRIVE_DRIVER: the S3 endpoint uses plain http"},
		} {
			var out, errOut bytes.Buffer
			origo.Builtin(bootstrapOptions(readDotEnv(t, production...)), []string{command}, &out, &errOut)
			got := out.String() + errOut.String()
			for _, w := range want {
				if !strings.Contains(got, w) {
					t.Errorf("%s does not show %q:\n%s", command, w, got)
				}
			}
			for _, secret := range []string{testAK, testSK, s.URL} {
				if strings.Contains(got, secret) {
					t.Errorf("%s shows %q", command, secret)
				}
			}
		}
		var out, errOut bytes.Buffer
		if _, code := origo.Builtin(bootstrapOptions(readDotEnv(t, production[:3]...)), []string{"env:check"}, &out, &errOut); code == 0 || !strings.Contains(out.String()+errOut.String(), "set both AWS_ACCESS_KEY_ID") {
			t.Errorf("env:check with half a pair of keys = %d:\n%s%s", code, &out, &errOut)
		}
		_, err := origo.New(bootstrapOptions(origo.NewEnv(map[string]string{"DRIVE_DRIVER": "s3", "DRIVE_URL": testCreds + "?endpoint=" + testHost})))
		if err == nil || !strings.Contains(err.Error(), "invalid endpoint") || strings.Contains(err.Error(), testHost) || strings.Contains(err.Error(), testSK) {
			t.Errorf("New with a bad URL = %v", err)
		}
	})
}
