package ses_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	netmail "net/mail"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/service/sesv2"
	"github.com/aws/aws-sdk-go-v2/service/sesv2/types"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/mail"
	"github.com/go-origo/origo/mail/mailtest"
	"github.com/go-origo/origo/mail/ses"
)

const (
	accessKey = "AKIDEXAMPLE"
	secretKey = "wJalrXUtnFEMI/K7MDENG+bPxRfiCYsupersecret"
	region    = "eu-west-1"
)

// sendRequest is the JSON body of SES v2 SendEmail.
type sendRequest struct {
	FromEmailAddress     string
	ConfigurationSetName string
	Destination          struct{ ToAddresses, CcAddresses, BccAddresses []string }
	Content              struct{ Raw struct{ Data []byte } }
	EmailTags            []struct{ Name, Value string }
}

type reply struct {
	status    int
	errorType string
	body      string
}

// fakeSES is an SES v2 endpoint that checks each request's SigV4 signature
// against the credentials it knows and answers with the queued replies, then 200.
type fakeSES struct {
	*httptest.Server
	t        *testing.T
	mu       sync.Mutex
	requests []sendRequest
	replies  []reply
	keyID    string
	secret   string
	// badSignatures counts rejected signatures instead of failing the test.
	badSignatures int
	expectBad     bool
}

func newFake(t *testing.T, replies ...reply) *fakeSES {
	t.Helper()
	f := &fakeSES{t: t, replies: replies, keyID: accessKey, secret: secretKey}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeSES) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	if r.Method != http.MethodPost || r.URL.Path != "/v2/email/outbound-emails" {
		f.t.Errorf("request %s %s", r.Method, r.URL.Path)
	}
	if err := f.verifySignature(r.Context(), r, body); err != nil {
		f.mu.Lock()
		f.badSignatures++
		f.mu.Unlock()
		if !f.expectBad {
			f.t.Errorf("signature: %v", err)
		}
		w.Header().Set("X-Amzn-ErrorType", "InvalidSignatureException")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"message":"The request signature we calculated does not match the signature you provided."}`)
		return
	}
	var in sendRequest
	if err := json.Unmarshal(body, &in); err != nil {
		f.t.Errorf("body: %v", err)
	}
	f.mu.Lock()
	f.requests = append(f.requests, in)
	var next *reply
	if len(f.replies) > 0 {
		next = &f.replies[0]
		f.replies = f.replies[1:]
	}
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if next != nil {
		if next.errorType != "" {
			w.Header().Set("X-Amzn-ErrorType", next.errorType)
		}
		w.WriteHeader(next.status)
		_, _ = io.WriteString(w, next.body)
		return
	}
	_, _ = io.WriteString(w, `{"MessageId":"0100018c-0000-0000-0000-000000000000-000000"}`)
}

// verifySignature re-signs the request's signed headers with the fake's
// credentials and compares the result with the client's Authorization header.
func (f *fakeSES) verifySignature(ctx context.Context, r *http.Request, body []byte) error {
	auth := r.Header.Get("Authorization")
	rest, ok := strings.CutPrefix(auth, "AWS4-HMAC-SHA256 ")
	if !ok {
		return errors.New("not SigV4: " + auth)
	}
	parts := map[string]string{}
	for p := range strings.SplitSeq(rest, ",") {
		k, v, _ := strings.Cut(strings.TrimSpace(p), "=")
		parts[k] = v
	}
	date := r.Header.Get("X-Amz-Date")
	at, err := time.Parse("20060102T150405Z", date)
	if err != nil {
		return err
	}
	scope := f.keyID + "/" + date[:8] + "/" + region + "/ses/aws4_request"
	if parts["Credential"] != scope {
		return errors.New("credential scope " + parts["Credential"] + ", want " + scope)
	}
	clone, err := http.NewRequestWithContext(ctx, r.Method, "http://"+r.Host+r.URL.RequestURI(), bytes.NewReader(body))
	if err != nil {
		return err
	}
	for h := range strings.SplitSeq(parts["SignedHeaders"], ";") {
		if h != "host" {
			clone.Header[http.CanonicalHeaderKey(h)] = r.Header.Values(h)
		}
	}
	clone.Header.Del("Authorization")
	sum := sha256.Sum256(body)
	creds := aws.Credentials{AccessKeyID: f.keyID, SecretAccessKey: f.secret}
	if err := v4.NewSigner().SignHTTP(ctx, creds, clone, hex.EncodeToString(sum[:]), "ses", region, at); err != nil {
		return err
	}
	want := clone.Header.Get("Authorization")
	if want != auth {
		return errors.New("signature mismatch")
	}
	return nil
}

func (f *fakeSES) last(t *testing.T) sendRequest {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.requests) == 0 {
		t.Fatal("no SendEmail request")
	}
	return f.requests[len(f.requests)-1]
}

func client(f *fakeSES, attempts int) *sesv2.Client {
	return sesv2.New(sesv2.Options{
		Region: region,
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: accessKey, SecretAccessKey: secretKey, Source: "test"}, nil
		}),
		BaseEndpoint:     aws.String(f.URL),
		HTTPClient:       f.Client(),
		RetryMaxAttempts: attempts,
	})
}

func transport(t *testing.T, f *fakeSES, opts ...ses.Option) *ses.Transport {
	t.Helper()
	tr, err := ses.NewTransport(client(f, 1), opts...)
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

func message() mail.Message {
	return mail.Message{
		From:    mail.NamedAddr("Acme", "from@example.com"),
		To:      []mail.Address{mail.Addr("to@example.com")},
		Cc:      []mail.Address{mail.Addr("cc@example.com")},
		Bcc:     []mail.Address{mail.Addr("hidden@example.com")},
		ReplyTo: []mail.Address{mail.Addr("reply@example.com")},
		Subject: "Héllo",
		Text:    "plain",
		HTML:    "<p>html</p>",
		Headers: map[string]string{"X-Entity-Ref-ID": "42"},
	}
}

// cleanAWSEnv keeps the machine's AWS configuration out of a test.
func cleanAWSEnv(t *testing.T) {
	t.Helper()
	none := filepath.Join(t.TempDir(), "none")
	for k, v := range map[string]string{
		"AWS_CONFIG_FILE": none, "AWS_SHARED_CREDENTIALS_FILE": none, "AWS_PROFILE": "", "AWS_DEFAULT_PROFILE": "",
		"AWS_REGION": "", "AWS_DEFAULT_REGION": "", "AWS_ENDPOINT_URL": "", "AWS_ENDPOINT_URL_SESV2": "",
		"AWS_ACCESS_KEY_ID": "", "AWS_SECRET_ACCESS_KEY": "", "AWS_SESSION_TOKEN": "",
		"AWS_EC2_METADATA_DISABLED": "true", "AWS_MAX_ATTEMPTS": "",
	} {
		t.Setenv(k, v)
	}
}

func TestContract(t *testing.T) {
	mailtest.Run(t, transport(t, newFake(t)))
}

func TestRawMessage(t *testing.T) {
	f := newFake(t)
	m := message()
	m.Attachments = []mail.Attachment{
		mail.AttachBytes("invoice.pdf", "application/pdf", []byte("%PDF-1.7")),
		{Filename: "logo.png", ContentType: "image/png", Data: []byte{0x89, 'P', 'N', 'G'}, Inline: true, ContentID: "logo"},
	}
	m.Metadata = map[string]string{"user_id": "42"}
	m.Tags = []string{"welcome", "user_id"}
	if err := transport(t, f, ses.WithConfigurationSet("transactional")).Send(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	in := f.last(t)
	if in.FromEmailAddress != "from@example.com" || in.ConfigurationSetName != "transactional" {
		t.Errorf("from %q, configuration set %q", in.FromEmailAddress, in.ConfigurationSetName)
	}
	d := in.Destination
	if !slices.Equal(d.ToAddresses, []string{"to@example.com"}) || !slices.Equal(d.CcAddresses, []string{"cc@example.com"}) || !slices.Equal(d.BccAddresses, []string{"hidden@example.com"}) {
		t.Errorf("destination %+v", d)
	}
	tags, _ := json.Marshal(in.EmailTags)
	if string(tags) != `[{"Name":"user_id","Value":"42"},{"Name":"welcome","Value":"true"}]` {
		t.Errorf("tags %s", tags)
	}

	raw := in.Content.Raw.Data
	if bytes.Contains(raw, []byte("hidden@example.com")) {
		t.Error("Bcc leaked into the raw message")
	}
	msg, err := netmail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	dec := new(mime.WordDecoder)
	subject, _ := dec.DecodeHeader(msg.Header.Get("Subject"))
	for k, want := range map[string]string{"From": `"Acme" <from@example.com>`, "To": "<to@example.com>", "Cc": "<cc@example.com>", "Reply-To": "<reply@example.com>", "X-Entity-Ref-Id": "42"} {
		if got := msg.Header.Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	if subject != "Héllo" || msg.Header.Get("Message-Id") == "" || msg.Header.Get("Date") == "" {
		t.Errorf("headers %v", msg.Header)
	}
	mt, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if err != nil || mt != "multipart/mixed" {
		t.Fatalf("content type %q %v", mt, err)
	}
	mr := multipart.NewReader(msg.Body, params["boundary"])
	var files []string
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if name := p.FileName(); name != "" {
			data, _ := io.ReadAll(base64.NewDecoder(base64.StdEncoding, p))
			files = append(files, name+"="+string(data)+"|"+p.Header.Get("Content-Id"))
		}
	}
	if !slices.Equal(files, []string{"invoice.pdf=%PDF-1.7|", "logo.png=\x89PNG|<logo>"}) {
		t.Errorf("attachments %q", files)
	}
}

func TestInvalidMessages(t *testing.T) {
	tests := []struct {
		name string
		edit func(*mail.Message)
	}{
		{"tag chars", func(m *mail.Message) { m.Tags = []string{"a b"} }},
		{"metadata value", func(m *mail.Message) { m.Metadata = map[string]string{"k": "v.1"} }},
		{"header injection", func(m *mail.Message) { m.Subject = "x\r\nBcc: evil@example.com" }},
		{"no from", func(m *mail.Message) { m.From = mail.Address{} }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake(t)
			m := message()
			tt.edit(&m)
			err := transport(t, f).Send(t.Context(), m)
			if !errors.Is(err, mail.ErrInvalidMessage) && !errors.Is(err, mail.ErrMissingFrom) {
				t.Fatalf("got %v", err)
			}
			if len(f.requests) != 0 {
				t.Fatal("invalid message was sent")
			}
		})
	}
}

func TestAPIErrors(t *testing.T) {
	tests := []struct {
		name   string
		reply  reply
		kind   error
		detail string
		as     func(error) bool
	}{
		{"message rejected", reply{400, "MessageRejected", `{"message":"Email address is not verified. The following identities failed the check in region EU-WEST-1: from@example.com"}`}, mail.ErrRejected, "Email address is not verified",
			func(err error) bool { _, ok := errors.AsType[*types.MessageRejected](err); return ok }},
		{"domain not verified", reply{400, "MailFromDomainNotVerifiedException", `{"message":"The sending domain isn't verified."}`}, mail.ErrRejected, "MailFromDomainNotVerifiedException",
			func(err error) bool {
				_, ok := errors.AsType[*types.MailFromDomainNotVerifiedException](err)
				return ok
			}},
		{"sending paused", reply{400, "SendingPausedException", `{"message":"Sending is paused for this account."}`}, mail.ErrRejected, "SendingPausedException", nil},
		{"configuration set", reply{404, "NotFoundException", `{"message":"Configuration set <x> does not exist."}`}, mail.ErrRejected, "NotFoundException", nil},
		{"throttled", reply{429, "TooManyRequestsException", `{"message":"Maximum sending rate exceeded."}`}, mail.ErrRateLimited, "rate limit",
			func(err error) bool { _, ok := errors.AsType[*types.TooManyRequestsException](err); return ok }},
		{"access denied", reply{403, "AccessDeniedException", `{"message":"User: arn:aws:iam::123456789012:user/app is not authorized to perform: ses:SendEmail"}`}, mail.ErrUnauthorized, "AccessDeniedException", nil},
		{"unrecognized client", reply{403, "UnrecognizedClientException", `{"message":"The security token included in the request is invalid."}`}, mail.ErrUnauthorized, "credentials", nil},
		{"unknown 400", reply{400, "", `{"message":"weird"}`}, mail.ErrRejected, "SES rejected", nil},
		{"server error", reply{500, "InternalFailure", `{"message":"internal"}`}, nil, "SES error (InternalFailure)", nil},
		{"control chars", reply{400, "BadRequestException", "{\"message\":\"bad\\r\\nX-Injected: 1\"}"}, mail.ErrRejected, "bad  X-Injected: 1", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake(t, tt.reply)
			err := transport(t, f).Send(t.Context(), message())
			if !errors.Is(err, mail.ErrDelivery) {
				t.Fatalf("not ErrDelivery: %v", err)
			}
			for _, k := range []error{mail.ErrUnauthorized, mail.ErrRateLimited, mail.ErrRejected} {
				if errors.Is(err, k) != (k == tt.kind) {
					t.Errorf("errors.Is(%v) = %v", k, k != tt.kind)
				}
			}
			if errors.Is(err, mail.ErrInvalidMessage) {
				t.Error("provider errors must not stop failover as ErrInvalidMessage")
			}
			if tt.as != nil && !tt.as(err) {
				t.Errorf("SDK error type not wrapped: %v", err)
			}
			msg := err.Error()
			if !strings.Contains(msg, tt.detail) || strings.ContainsAny(msg, "\r\n") || strings.Contains(msg, secretKey) {
				t.Errorf("message %q, want %q", msg, tt.detail)
			}
			if tt.kind == mail.ErrUnauthorized && strings.Contains(msg, "arn:aws") {
				t.Errorf("credential errors keep the provider message out: %q", msg)
			}
		})
	}
}

func TestThrottlingRetried(t *testing.T) {
	f := newFake(t, reply{429, "TooManyRequestsException", `{"message":"Maximum sending rate exceeded."}`})
	tr, err := ses.NewTransport(client(f, 2))
	if err != nil {
		t.Fatal(err)
	}
	if err := tr.Send(t.Context(), message()); err != nil {
		t.Fatal(err)
	}
	if len(f.requests) != 2 {
		t.Fatalf("%d requests, want 2", len(f.requests))
	}
}

func TestWrongCredentials(t *testing.T) {
	for _, tc := range []struct{ name, keyID, secret string }{
		{"access key", "AKIDOTHER", secretKey},
		{"secret key", accessKey, "another-secret"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake(t)
			f.keyID, f.secret, f.expectBad = tc.keyID, tc.secret, true
			err := transport(t, f).Send(t.Context(), message())
			if !errors.Is(err, mail.ErrUnauthorized) || strings.Contains(err.Error(), secretKey) || f.badSignatures != 1 {
				t.Fatalf("got %v after %d rejected signatures", err, f.badSignatures)
			}
		})
	}
}

func TestCancellation(t *testing.T) {
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-block }))
	defer srv.Close()
	defer close(block)
	tr, err := ses.NewTransport(client(&fakeSES{Server: srv}, 3))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = tr.Send(ctx, message())
	if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, mail.ErrDelivery) {
		t.Fatalf("got %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("send outlived its ctx")
	}
}

func TestNewTransport(t *testing.T) {
	if _, err := ses.NewTransport(nil); err == nil {
		t.Fatal("nil client accepted")
	}
	f := newFake(t)
	if _, err := ses.NewTransport(client(f, 1), ses.WithConfigurationSet("bad name")); err == nil {
		t.Fatal("bad configuration set accepted")
	}
}

func TestDriverURL(t *testing.T) {
	tests := []struct {
		url string
		ok  bool
	}{
		{"ses://default?region=eu-west-1", true},
		{"ses://?region=eu-west-1&configuration_set=transactional", true},
		{"SES://default/?region=eu-west-1&endpoint=https://email.eu-west-1.amazonaws.com", true},
		{"ses://" + accessKey + ":" + strings.ReplaceAll(secretKey, "/", "%2F") + "@default?region=eu-west-1", false},
		{"ses://email.example.com?region=eu-west-1", false},
		{"ses://default?region=EU_WEST", false},
		{"ses://default?region=eu-west-1&region=us-east-1", false},
		{"ses://default?secret=supersecret", false},
		{"ses://default?configuration_set=a.b", false},
		{"ses://default?endpoint=ftp://example.com", false},
		{"ses://default/path?region=eu-west-1", false},
		{"ses://default?region=eu-west-1;x", false},
		{"smtp://default?region=eu-west-1", false},
		{"ses:default", false},
	}
	for _, tt := range tests {
		t.Run(tt.url, func(t *testing.T) {
			err := ses.Driver.Validate(tt.url)
			if (err == nil) != tt.ok {
				t.Fatalf("validate: %v", err)
			}
			if err != nil && (strings.Contains(err.Error(), "supersecret") || strings.Contains(err.Error(), accessKey)) {
				t.Fatalf("quoted secret: %v", err)
			}
		})
	}
}

func TestOpen(t *testing.T) {
	cleanAWSEnv(t)
	if _, err := ses.Driver.Open("ses://default"); err == nil || !strings.Contains(err.Error(), "region") {
		t.Fatalf("Open without a region = %v", err)
	}
	t.Setenv("AWS_PROFILE", "no-such-profile")
	if _, err := ses.Driver.Open("ses://default?region=eu-west-1"); err == nil {
		t.Fatal("Open with a missing profile succeeded")
	}
	t.Setenv("AWS_PROFILE", "")

	// The default chain supplies the credentials; the URL the region,
	// configuration set and endpoint.
	f := newFake(t)
	t.Setenv("AWS_ACCESS_KEY_ID", accessKey)
	t.Setenv("AWS_SECRET_ACCESS_KEY", secretKey)
	t.Setenv("AWS_MAX_ATTEMPTS", "1")
	tr, err := ses.Driver.Open("ses://default?region=" + region + "&configuration_set=transactional&endpoint=" + f.URL)
	if err != nil {
		t.Fatal(err)
	}
	if err := tr.Send(t.Context(), message()); err != nil {
		t.Fatal(err)
	}
	if in := f.last(t); in.ConfigurationSetName != "transactional" {
		t.Fatalf("configuration set %q", in.ConfigurationSetName)
	}

	// AWS_REGION is used when the URL has none.
	t.Setenv("AWS_REGION", region)
	tr, err = ses.Driver.Open("ses://default?endpoint=" + f.URL)
	if err != nil {
		t.Fatal(err)
	}
	if err := tr.Send(t.Context(), message()); err != nil {
		t.Fatal(err)
	}
}

func TestApp(t *testing.T) {
	cleanAWSEnv(t)
	f := newFake(t)
	t.Setenv("AWS_ACCESS_KEY_ID", accessKey)
	t.Setenv("AWS_SECRET_ACCESS_KEY", secretKey)
	t.Setenv("AWS_MAX_ATTEMPTS", "1")
	var cmd *core.Command[core.NoInput, core.NoOutput]
	app, err := origo.New(origo.Options[core.App]{
		Env: origo.NewEnv(map[string]string{
			"MAIL_MAILERS": "ses", "MAIL_SES_DRIVER": "ses", "MAIL_SES_URL": "ses://default?region=" + region + "&endpoint=" + f.URL,
			"MAIL_FROM_ADDRESS": "from@example.com",
		}),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[mail.Config](cfg).Drivers = []mail.Driver{ses.Driver}
		},
		Routes: func(a *core.App) {
			cmd = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				if err := mail.To(mail.Addr("ada@example.com")).Bcc(mail.Addr("audit@example.com")).Use("ses").Send(ctx, mail.Message{Subject: "Hi", Text: "Welcome"}); err != nil {
					t.Error(err)
				}
				return core.NoOutput{}, nil
			})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = app.Close(t.Context()) }()
	if _, err := cmd.Call(t.Context(), core.NoInput{}); err != nil {
		t.Fatal(err)
	}
	in := f.last(t)
	if in.FromEmailAddress != "from@example.com" || !slices.Equal(in.Destination.BccAddresses, []string{"audit@example.com"}) {
		t.Fatalf("request %+v", in)
	}
}

func TestEnvCheck(t *testing.T) {
	cleanAWSEnv(t)
	for _, tc := range []struct {
		url  string
		code int
		want string
	}{
		{"ses://default?region=eu-west-1", 0, ""},
		{"ses://key:supersecret@default?region=eu-west-1", 1, "must not carry credentials"},
		{"ses://default?token=supersecret", 1, "unknown query parameter"},
	} {
		var out, errOut bytes.Buffer
		_, code := origo.Builtin(origo.Options[core.App]{
			Env: origo.NewEnv(map[string]string{"MAIL_DRIVER": "ses", "MAIL_URL": tc.url}),
			Configure: func(cfg *origo.Config, _ *origo.Env) {
				origo.Section[mail.Config](cfg).Drivers = []mail.Driver{ses.Driver}
			},
		}, []string{"env:check", "--example", ""}, &out, &errOut)
		all := out.String() + errOut.String()
		if code != tc.code || !strings.Contains(all, tc.want) || strings.Contains(all, "supersecret") {
			t.Errorf("%s: code %d: %s", tc.url, code, all)
		}
	}
}
