// Package ses is the Amazon SES driver of origo/mail, built on AWS SDK for Go
// v2 (SES API v2). It sends the raw MIME message the mail module builds, so
// attachments, inline parts and custom headers arrive exactly as the smtp
// driver would send them, with Bcc recipients only in the envelope.
//
// Register the driver in bootstrap and select it with MAIL_DRIVER=ses:
//
//	origo.Section[mail.Config](cfg).Drivers = []mail.Driver{ses.Driver}
//
//	MAIL_DRIVER=ses
//	MAIL_URL=ses://default?region=eu-west-1&configuration_set=transactional
//
// The URL host is "default" or empty, and every query parameter is optional:
// region (otherwise AWS_REGION or the shared config profile), configuration_set
// (the SES configuration set for event publishing), and endpoint (an
// http(s)://host[:port] base endpoint, such as a VPC endpoint or a local SES
// emulator; deploy:check warns about a plain-http endpoint, which carries the
// session token and the message in clear text). Credentials always come from
// the standard AWS chain: environment (AWS_ACCESS_KEY_ID,
// AWS_SECRET_ACCESS_KEY, AWS_SESSION_TOKEN), shared profiles (AWS_PROFILE), web
// identity, ECS or EC2 instance roles. Named mailers use
// MAIL_<NAME>_DRIVER=ses and MAIL_<NAME>_URL. Errors never quote the URL.
//
// The AWS SDK reads the process environment, not origo's .env file. To keep
// AWS_* variables there, export it in Configure (and handle the error):
//
//	err := env.Export()
//
// Message.Metadata entries become SES message tags (name and value), and each
// of Message.Tags becomes a tag whose value is "true": both are limited to
// ASCII letters, digits, "_" and "-", at most 256 bytes. Other tags fail before
// any request, like non-ASCII addresses, which SES does not support (write an
// internationalized domain in Punycode), with a *mail.Error of kind
// mail.ErrDelivery that matches mail.ErrRejected, not mail.ErrInvalidMessage, so a failover mailer still
// tries its next mailer.
//
// Failed sends return a *mail.Error of kind mail.ErrDelivery that also matches
// mail.ErrUnauthorized, mail.ErrRateLimited or mail.ErrRejected, and wraps the
// SDK error, so errors.AsType[*types.MessageRejected] works. A credential
// provider error (STS, SSO, ECS or EKS, before SES sees the request) matches
// mail.ErrUnauthorized, is never reported as a rejected message, and is not
// permanent, so the queue tries a message of mail.Queue again; it gives up one
// whose credentials SES itself refuses. Only throttled requests are retried
// here, within ctx: after a 5xx or a lost connection SES may already have
// accepted the email, and a retry would send it twice.
//
// For a custom client (AssumeRole, a custom HTTP client, or tests), pass it to
// NewTransport and set the result as mail.Config.Transport or
// MailerConfig.Transport. Such a client keeps its own retryer; the SDK's
// default one retries 5xx too. It is a separate module so AWS SDK v2 stays out of
// apps that do not use it.
package ses

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sesv2"
	"github.com/aws/aws-sdk-go-v2/service/sesv2/types"
	"github.com/aws/smithy-go"

	"github.com/go-origo/origo/mail"
)

// Name is the MAIL_DRIVER value that selects the driver.
const Name = "ses"

const (
	maxTagLen  = 256
	maxMessage = 300
)

// Driver connects origo/mail to Amazon SES. Register it in mail.Config.Drivers.
var Driver = mail.Driver{Name: Name, Open: open, Validate: validateURL, Deploy: deploy}

// API is the subset of *sesv2.Client the Transport uses.
type API interface {
	SendEmail(ctx context.Context, params *sesv2.SendEmailInput, optFns ...func(*sesv2.Options)) (*sesv2.SendEmailOutput, error)
}

// Option configures NewTransport.
type Option func(*Transport)

// WithConfigurationSet sends every message with the named SES configuration set.
func WithConfigurationSet(name string) Option {
	return func(t *Transport) { t.configurationSet = name }
}

// Transport is a mail.Transport that delivers through SES SendEmail with raw
// MIME content.
type Transport struct {
	client           API
	configurationSet string
}

var _ mail.Transport = (*Transport)(nil)

// NewTransport returns a Transport sending through client, typically a
// *sesv2.Client built by the app.
func NewTransport(client API, opts ...Option) (*Transport, error) {
	if client == nil {
		return nil, errors.New("ses: client must not be nil")
	}
	t := &Transport{client: client}
	for _, opt := range opts {
		opt(t)
	}
	if t.configurationSet != "" && !validName(t.configurationSet, 64) {
		return nil, errors.New("ses: configuration set name must be 1-64 ASCII letters, digits, _ or -")
	}
	return t, nil
}

type options struct {
	region           string
	configurationSet string
	endpoint         string
}

var queryParams = []string{"region", "configuration_set", "endpoint"}

// parseURL never quotes rawURL or a query value: a mistyped URL may hold a secret.
func parseURL(rawURL string) (options, error) {
	u, err := url.Parse(rawURL)
	if err != nil || !strings.EqualFold(u.Scheme, Name) || u.Opaque != "" {
		return options{}, errors.New("ses: invalid URL: use ses://default?region=REGION")
	}
	if u.User != nil {
		return options{}, errors.New("ses: URL must not carry credentials: use the AWS credential chain (AWS_ACCESS_KEY_ID, AWS_PROFILE, IAM roles)")
	}
	if h := u.Host; h != "" && h != "default" {
		return options{}, errors.New(`ses: URL host must be "default": use ses://default?region=REGION`)
	}
	if (u.Path != "" && u.Path != "/") || u.Fragment != "" {
		return options{}, errors.New("ses: URL takes no path or fragment: use ses://default?region=REGION")
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return options{}, errors.New("ses: invalid query string")
	}
	var o options
	for k, vals := range q {
		if !slices.Contains(queryParams, k) {
			return options{}, fmt.Errorf("ses: unknown query parameter (supported: %s)", strings.Join(queryParams, ", "))
		}
		if len(vals) > 1 {
			return options{}, fmt.Errorf("ses: duplicate query parameter %q", k)
		}
		v := vals[0]
		switch k {
		case "region":
			if !validRegion(v) {
				return options{}, errors.New("ses: invalid region")
			}
			o.region = v
		case "configuration_set":
			if !validName(v, 64) {
				return options{}, errors.New("ses: configuration_set must be 1-64 ASCII letters, digits, _ or -")
			}
			o.configurationSet = v
		case "endpoint":
			ep, err := url.Parse(v)
			if err != nil || (ep.Scheme != "http" && ep.Scheme != "https") || ep.Hostname() == "" || ep.User != nil || ep.RawQuery != "" || ep.Fragment != "" {
				return options{}, errors.New("ses: invalid endpoint: use http://host[:port] or https://host[:port]")
			}
			o.endpoint = v
		}
	}
	return o, nil
}

func validRegion(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

func validName(s string, maxLen int) bool {
	if s == "" || len(s) > maxLen {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

func validateURL(rawURL string) error {
	o, err := parseURL(rawURL)
	if err != nil {
		return err
	}
	_, err = loadConfig(o)
	return err
}

// loadConfig reads the environment and the shared config files, without any
// request: credentials are resolved lazily, on the first send.
func loadConfig(o options) (aws.Config, error) {
	var load []func(*awsconfig.LoadOptions) error
	if o.region != "" {
		load = append(load, awsconfig.WithRegion(o.region))
	}
	cfg, err := awsconfig.LoadDefaultConfig(context.Background(), load...)
	if err != nil {
		return aws.Config{}, errors.New("ses: failed to load the AWS configuration (check AWS_PROFILE and the shared config files)")
	}
	if cfg.Region == "" {
		return aws.Config{}, errors.New("ses: region is required: set ?region=... in the URL or AWS_REGION in the process environment (the AWS SDK does not read .env: call env.Export in Configure)")
	}
	return cfg, nil
}

// deploy warns about a plain-http endpoint, which carries the signed request,
// the AWS session token and the whole message in clear text.
func deploy(rawURL string) []string {
	o, err := parseURL(rawURL)
	if err != nil || o.endpoint == "" {
		return nil
	}
	if ep, err := url.Parse(o.endpoint); err == nil && strings.EqualFold(ep.Scheme, "http") {
		return []string{"SES endpoint uses plain http: the AWS session token and messages may travel in clear text"}
	}
	return nil
}

func open(rawURL string) (mail.Transport, error) {
	o, err := parseURL(rawURL)
	if err != nil {
		return nil, err
	}
	cfg, err := loadConfig(o)
	if err != nil {
		return nil, err
	}
	client := sesv2.NewFromConfig(cfg, func(opts *sesv2.Options) {
		// SES has no idempotency key: only a throttled request, which it
		// did not accept, is safe to send again.
		opts.Retryer = retry.NewStandard(func(so *retry.StandardOptions) {
			so.Retryables = []retry.IsErrorRetryable{retry.RetryableErrorCode{Codes: retry.DefaultThrottleErrorCodes}}
		})
		if o.endpoint != "" {
			opts.BaseEndpoint = aws.String(o.endpoint)
		}
	})
	var topts []Option
	if o.configurationSet != "" {
		topts = append(topts, WithConfigurationSet(o.configurationSet))
	}
	return NewTransport(client, topts...)
}

// unsupported reports a message the mail module accepts but SES would refuse.
// It matches mail.ErrRejected, not mail.ErrInvalidMessage, so a failover
// mailer still tries the next mailer, which may deliver it.
func unsupported(detail string) error {
	return &mail.Error{Kind: mail.ErrDelivery, Mailer: Name, Op: "send", Detail: detail, Err: mail.ErrRejected}
}

func emails(addrs []mail.Address) []string {
	if len(addrs) == 0 {
		return nil
	}
	out := make([]string, len(addrs))
	for i, a := range addrs {
		out[i] = a.Email
	}
	return out
}

func tags(msg mail.Message) ([]types.MessageTag, error) {
	var out []types.MessageTag
	for _, k := range slices.Sorted(maps.Keys(msg.Metadata)) {
		if !validName(k, maxTagLen) || !validName(msg.Metadata[k], maxTagLen) {
			return nil, unsupported("metadata keys and values must be 1-256 ASCII letters, digits, _ or -")
		}
		out = append(out, types.MessageTag{Name: aws.String(k), Value: aws.String(msg.Metadata[k])})
	}
	for _, t := range msg.Tags {
		if !validName(t, maxTagLen) {
			return nil, unsupported("tags must be 1-256 ASCII letters, digits, _ or -")
		}
		if _, dup := msg.Metadata[t]; dup || slices.ContainsFunc(out, func(x types.MessageTag) bool { return *x.Name == t }) {
			continue
		}
		out = append(out, types.MessageTag{Name: aws.String(t), Value: aws.String("true")})
	}
	return out, nil
}

// Send delivers msg with one SendEmail call carrying the raw MIME message.
func (t *Transport) Send(ctx context.Context, msg mail.Message) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, a := range slices.Concat([]mail.Address{msg.From}, msg.To, msg.Cc, msg.Bcc, msg.ReplyTo) {
		if strings.ContainsFunc(a.Email, func(r rune) bool { return r > 0x7f }) {
			return unsupported("SES does not support non-ASCII addresses; write an internationalized domain in Punycode (xn--...)")
		}
	}
	tg, err := tags(msg)
	if err != nil {
		return err
	}
	raw, err := mail.EncodeMIME(ctx, msg)
	if err != nil {
		return err
	}
	in := &sesv2.SendEmailInput{
		// The envelope sender; the From header stays the one in raw.
		FromEmailAddress: aws.String(msg.From.Email),
		Destination: &types.Destination{
			ToAddresses:  emails(msg.To),
			CcAddresses:  emails(msg.Cc),
			BccAddresses: emails(msg.Bcc),
		},
		Content:   &types.EmailContent{Raw: &types.RawMessage{Data: raw}},
		EmailTags: tg,
	}
	if t.configurationSet != "" {
		in.ConfigurationSetName = aws.String(t.configurationSet)
	}
	if _, err := t.client.SendEmail(ctx, in); err != nil {
		return deliveryError(err)
	}
	return nil
}

var (
	unauthorizedCodes = []string{
		"AccessDenied", "AccessDeniedException", "UnrecognizedClientException", "InvalidClientTokenId",
		"InvalidSignatureException", "SignatureDoesNotMatch", "IncompleteSignature", "MissingAuthenticationToken",
		"ExpiredToken", "ExpiredTokenException", "NotAuthorized",
	}
	rateLimitedCodes = []string{
		"TooManyRequestsException", "ThrottlingException", "Throttling",
		"ThrottledException", "RequestLimitExceeded",
	}
)

// notFetched is a failure to get credentials. SES did not refuse them, and the credential
// provider may work again soon, so origo/queue tries a queued email again.
type notFetched struct{ error }

func (e notFetched) Unwrap() error { return e.error }
func (notFetched) Permanent() bool { return false }

// endpointError is the failure of the credential endpoint of ECS or EKS Pod Identity, whose
// client is internal to the SDK and names no service. No API error of a service has a status
// itself: that is in the *awshttp.ResponseError around it.
type endpointError interface {
	smithy.APIError
	HTTPStatusCode() int
}

func deliveryError(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return &mail.Error{Kind: mail.ErrDelivery, Mailer: Name, Op: "send", Detail: "SES request canceled", Err: err}
	}
	apiErr, ok := errors.AsType[smithy.APIError](err)
	if !ok {
		// The last provider of the AWS chain is the EC2 instance role: its
		// failure means that no provider had credentials.
		if op := credentialOperation(err); op != nil && op.ServiceID == "ec2imds" {
			return &mail.Error{Kind: mail.ErrDelivery, Mailer: Name, Op: "send", Detail: "SES found no AWS credentials in the process environment, profile or IAM role", Err: notFetched{errors.Join(mail.ErrUnauthorized, err)}}
		}
		return &mail.Error{Kind: mail.ErrDelivery, Mailer: Name, Op: "send", Detail: "SES request failed", Err: err}
	}
	code := apiErr.ErrorCode()
	if !validName(code, 128) {
		code = "unknown"
	}
	status, service := 0, ""
	if re, ok := errors.AsType[*awshttp.ResponseError](err); ok {
		status = re.HTTPStatusCode()
	}
	if op := credentialOperation(err); op != nil {
		service = op.ServiceID
		if !validName(service, 64) {
			service = "unknown"
		}
	} else if e, ok := errors.AsType[endpointError](err); ok {
		service, status = "credential endpoint", e.HTTPStatusCode()
	}
	var kind error
	var detail string
	if service != "" {
		// SES never saw the request: the API error is from the credential
		// provider (STS, SSO, ECS, EKS), so it says nothing about the message, and
		// its text may describe the identity setup.
		switch {
		case slices.Contains(rateLimitedCodes, code) || status == http.StatusTooManyRequests:
			kind = mail.ErrRateLimited
		case apiErr.ErrorFault() == smithy.FaultClient || (status >= 400 && status < 500):
			kind = mail.ErrUnauthorized
		}
		detail = "SES could not obtain AWS credentials (" + service + " " + code + ")"
		if kind != nil {
			err = errors.Join(kind, err)
		}
		return &mail.Error{Kind: mail.ErrDelivery, Mailer: Name, Op: "send", Detail: detail, Err: notFetched{err}}
	}
	switch {
	case slices.Contains(unauthorizedCodes, code) || status == http.StatusUnauthorized || status == http.StatusForbidden:
		kind, detail = mail.ErrUnauthorized, "SES rejected the AWS credentials ("+code+")"
	case slices.Contains(rateLimitedCodes, code) || status == http.StatusTooManyRequests:
		kind, detail = mail.ErrRateLimited, "SES rate limit exceeded ("+code+")"
	case apiErr.ErrorFault() == smithy.FaultClient || (status >= 400 && status < 500):
		kind, detail = mail.ErrRejected, "SES rejected the message ("+code+")"
		if m := sanitize(apiErr.ErrorMessage()); m != "" {
			detail += ": " + m
		}
	default:
		detail = "SES error (" + code + ")"
	}
	if kind == nil {
		return &mail.Error{Kind: mail.ErrDelivery, Mailer: Name, Op: "send", Detail: detail, Err: err}
	}
	return &mail.Error{Kind: mail.ErrDelivery, Mailer: Name, Op: "send", Detail: detail, Err: errors.Join(kind, err)}
}

// credentialOperation returns the innermost operation of an AWS service other
// than SES in err, such as STS AssumeRoleWithWebIdentity, whose failure means
// the credentials could not be retrieved, or nil.
func credentialOperation(err error) *smithy.OperationError {
	var found *smithy.OperationError
	var walk func(error)
	walk = func(err error) {
		for err != nil {
			if op, ok := err.(*smithy.OperationError); ok && op.ServiceID != sesv2.ServiceID {
				found = op
			}
			switch u := err.(type) {
			case interface{ Unwrap() []error }:
				for _, e := range u.Unwrap() {
					walk(e)
				}
				return
			case interface{ Unwrap() error }:
				err = u.Unwrap()
			default:
				return
			}
		}
	}
	walk(err)
	return found
}

func sanitize(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return ' '
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if len(s) > maxMessage {
		s = strings.ToValidUTF8(s[:maxMessage], "") + "..."
	}
	return s
}
