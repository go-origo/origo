// Package s3 is the S3-compatible object storage driver of origo/drive, built
// on AWS SDK for Go v2. Register it in bootstrap:
//
//	origo.Section[drive.Config](cfg).Drivers = []drive.Driver{s3.Driver}
//
// and set the bucket, the endpoint and the keys in the process environment or in
// .env, as the console of the service shows them. The endpoint is without the
// bucket, which some consoles append to it:
//
//	DRIVE_DRIVER=s3
//	DRIVE_URL=s3://uploads?endpoint=https://ACCOUNT.r2.cloudflarestorage.com
//	AWS_ACCESS_KEY_ID=...
//	AWS_SECRET_ACCESS_KEY=...
//
// DRIVE_URL for each service, with a bucket called uploads:
//
//	AWS S3               s3://uploads?region=eu-central-1
//	Cloudflare R2        s3://uploads?endpoint=https://ACCOUNT.r2.cloudflarestorage.com
//	Backblaze B2         s3://uploads?endpoint=https://s3.us-west-004.backblazeb2.com
//	DigitalOcean Spaces  s3://uploads?endpoint=https://nyc3.digitaloceanspaces.com
//	Tigris               s3://uploads?endpoint=https://t3.storage.dev&region=auto
//	IDrive e2            s3://uploads?endpoint=https://s3.us-west-1.idrivee2.com
//	MinIO                s3://uploads?endpoint=http://minio:9000
//
// Only MinIO is tested against the real service, in CI. For the others the
// tests check the requests the driver sends to such an endpoint.
//
// A path after the bucket is a prefix of every key: s3://uploads/prod?region=...
// The query parameters are:
//
//   - endpoint: the URL of the service, http(s)://host[:port], without the
//     bucket. Without it the service is AWS S3.
//   - region: the default is AWS_REGION, AWS_DEFAULT_REGION or the region of the
//     AWS profile. Without an endpoint one of them is required. With an endpoint,
//     the region in a host such as s3.us-west-004.backblazeb2.com, or "auto" on
//     Cloudflare R2, comes before them, and us-east-1 after them.
//   - path_style: true puts the bucket in the path instead of the host name. The
//     default is true when the endpoint's host has no dot or is an IP address,
//     as in http://minio:9000 and http://127.0.0.1:9000. Set it for a server
//     without a wildcard DNS name, such as http://minio.internal.example.com, or
//     under a path, such as https://example.com/s3.
//   - acl: true sends canned ACLs and supports SetVisibility. The default is
//     false: AWS buckets with Bucket Owner Enforced, R2 and B2 have no object
//     ACLs.
//   - session_token: with keys in the URL.
//
// The keys are AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY, with
// AWS_SESSION_TOKEN for temporary ones. Disks with different keys put them in
// their own URL, percent-encoded: s3://key:secret@uploads?endpoint=... Without
// any, the AWS SDK finds them: shared profile, SSO, web identity, ECS or EC2 role.
// Starting the app does not contact the service, and errors show neither the URL
// nor the keys.
//
// With an endpoint, the driver sends a checksum only where S3 requires one and
// does not sign Accept-Encoding, since some services refuse the SDK's default
// checksums and some proxies rewrite that header.
//
// A presigned upload URL binds the Content-Type and ACL it was signed for, but
// not a size: S3 does not enforce PutOptions.MaxBytes on it. List does not read
// each object's ACL or content type, so it reports every file as private.
//
// For custom AWS SDK clients (AssumeRole, custom HTTP transport, or testing),
// pass your client directly to NewStore and assign it to drive.Config.Store.
//
// It is a separate module so AWS SDK v2 stays out of apps that only use memory
// or local disks.
package s3

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/drive"
)

const (
	// DefaultPartSize is the default threshold and part size (5 MiB, S3's
	// minimum multipart part size) used when switching Put to multipart upload.
	DefaultPartSize int64 = 5 << 20

	maxMultipartParts = 10000
	maxPresignTTL     = 7 * 24 * time.Hour
	allUsersACLURI    = "http://acs.amazonaws.com/groups/global/AllUsers"
	abortTimeout      = 10 * time.Second

	defaultRegion = "us-east-1"
)

var awsVars = []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_REGION", "AWS_DEFAULT_REGION"}

// Driver connects origo/drive to S3-compatible object storage. Its Open reads the
// AWS_* variables of the process only; in an app they come from .env too.
var Driver = drive.Driver{
	Name: "s3",
	Open: func(url string) (drive.Store, error) {
		vars := make(map[string]string, len(awsVars))
		for _, name := range awsVars {
			vars[name] = os.Getenv(name)
		}
		return open(url, vars)
	},
	Vars:     awsVars,
	OpenVars: func(url string, vars map[string]string) (drive.Store, error) { return open(url, vars) },
	Validate: func(url string) error {
		_, err := parseURL(url)
		return err
	},
	Deploy: deploy,
}

// API is the narrow subset of *awss3.Client used by Store.
type API interface {
	PutObject(ctx context.Context, params *awss3.PutObjectInput, optFns ...func(*awss3.Options)) (*awss3.PutObjectOutput, error)
	CreateMultipartUpload(ctx context.Context, params *awss3.CreateMultipartUploadInput, optFns ...func(*awss3.Options)) (*awss3.CreateMultipartUploadOutput, error)
	UploadPart(ctx context.Context, params *awss3.UploadPartInput, optFns ...func(*awss3.Options)) (*awss3.UploadPartOutput, error)
	CompleteMultipartUpload(ctx context.Context, params *awss3.CompleteMultipartUploadInput, optFns ...func(*awss3.Options)) (*awss3.CompleteMultipartUploadOutput, error)
	AbortMultipartUpload(ctx context.Context, params *awss3.AbortMultipartUploadInput, optFns ...func(*awss3.Options)) (*awss3.AbortMultipartUploadOutput, error)
	GetObject(ctx context.Context, params *awss3.GetObjectInput, optFns ...func(*awss3.Options)) (*awss3.GetObjectOutput, error)
	HeadObject(ctx context.Context, params *awss3.HeadObjectInput, optFns ...func(*awss3.Options)) (*awss3.HeadObjectOutput, error)
	DeleteObject(ctx context.Context, params *awss3.DeleteObjectInput, optFns ...func(*awss3.Options)) (*awss3.DeleteObjectOutput, error)
	ListObjectsV2(ctx context.Context, params *awss3.ListObjectsV2Input, optFns ...func(*awss3.Options)) (*awss3.ListObjectsV2Output, error)
	PutObjectAcl(ctx context.Context, params *awss3.PutObjectAclInput, optFns ...func(*awss3.Options)) (*awss3.PutObjectAclOutput, error)
	GetObjectAcl(ctx context.Context, params *awss3.GetObjectAclInput, optFns ...func(*awss3.Options)) (*awss3.GetObjectAclOutput, error)
}

// PresignAPI is the narrow subset of *awss3.PresignClient used by Store to
// implement drive.Signer.
type PresignAPI interface {
	PresignGetObject(ctx context.Context, params *awss3.GetObjectInput, optFns ...func(*awss3.PresignOptions)) (*v4.PresignedHTTPRequest, error)
	PresignPutObject(ctx context.Context, params *awss3.PutObjectInput, optFns ...func(*awss3.PresignOptions)) (*v4.PresignedHTTPRequest, error)
}

// Options configures NewStore.
type Options struct {
	// Bucket is the target S3 bucket name (required).
	Bucket string
	// Prefix is an optional key prefix prepended to every object path inside
	// Bucket (for example "uploads/prod").
	Prefix string
	// UseACL sends S3 canned ACLs (public-read / private) on Put, queries
	// GetObjectAcl on Open/Stat, and enables SetVisibility. Leave false for
	// buckets with ACLs disabled (AWS S3 Bucket Owner Enforced, Cloudflare R2).
	UseACL bool
	// PartSize sets the threshold and chunk size for streaming multipart uploads.
	// Zero selects DefaultPartSize (5 MiB). Real S3 backends require at least 5 MiB.
	PartSize int64
	// PresignClient overrides the presigner used by TemporaryURL and
	// TemporaryUploadURL. When nil and client is *awss3.Client, one is created
	// automatically via awss3.NewPresignClient.
	PresignClient PresignAPI
}

// Store is an S3-backed drive.Store and drive.Signer.
type Store struct {
	client   API
	presign  PresignAPI
	bucket   string
	prefix   string
	useACL   bool
	partSize int64
}

var (
	_ drive.Store  = (*Store)(nil)
	_ drive.Signer = (*Store)(nil)
)

// NewStore returns a Store backed by client (typically *awss3.Client).
func NewStore(client API, opts Options) (*Store, error) {
	if client == nil {
		return nil, errors.New("s3: client must not be nil")
	}
	bucket := strings.TrimSpace(opts.Bucket)
	if bucket == "" {
		return nil, errors.New("s3: Bucket is required")
	}
	prefix, err := cleanPrefix(opts.Prefix)
	if err != nil {
		return nil, err
	}
	partSize := opts.PartSize
	if partSize < 0 {
		return nil, errors.New("s3: PartSize must not be negative")
	}
	if partSize == 0 {
		partSize = DefaultPartSize
	}
	presign := opts.PresignClient
	if presign == nil {
		if c, ok := client.(*awss3.Client); ok {
			presign = awss3.NewPresignClient(c)
		}
	}
	return &Store{
		client:   client,
		presign:  presign,
		bucket:   bucket,
		prefix:   prefix,
		useACL:   opts.UseACL,
		partSize: partSize,
	}, nil
}

func deploy(rawURL string) []string {
	p, err := parseURL(rawURL)
	if err != nil || !strings.HasPrefix(strings.ToLower(p.Endpoint), "http:") {
		return nil
	}
	return []string{"the S3 endpoint uses plain http: files travel in clear text"}
}

// open returns the store of rawURL; vars holds the values of awsVars. optFns
// change the client in tests.
func open(rawURL string, vars map[string]string, optFns ...func(*awss3.Options)) (drive.Store, error) {
	p, err := parseURL(rawURL)
	if err != nil {
		return nil, err
	}
	accessKey, secretKey, token := p.AccessKey, p.SecretKey, p.SessionToken
	if accessKey == "" {
		accessKey, secretKey, token = vars["AWS_ACCESS_KEY_ID"], vars["AWS_SECRET_ACCESS_KEY"], vars["AWS_SESSION_TOKEN"]
		if (accessKey == "") != (secretKey == "") {
			return nil, errors.New("s3: set both AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY, or neither")
		}
	}
	region := cmp.Or(p.Region, vars["AWS_REGION"], vars["AWS_DEFAULT_REGION"])
	var creds aws.CredentialsProvider
	if accessKey != "" {
		creds = credentials.NewStaticCredentialsProvider(accessKey, secretKey, token)
	}

	cfg := aws.Config{Region: region, Credentials: creds}
	// A URL that says everything needs nothing of the machine's AWS configuration.
	if p.AccessKey == "" || region == "" {
		cfg, err = awsconfig.LoadDefaultConfig(context.Background(), awsconfig.WithRegion(region), awsconfig.WithCredentialsProvider(creds))
		if err != nil {
			return nil, errors.New("s3: failed to load default AWS config")
		}
	}
	if cfg.Region == "" && p.Endpoint != "" {
		cfg.Region = defaultRegion
	}
	if cfg.Region == "" {
		return nil, errors.New("s3: region is required: add ?region=REGION to the URL or set AWS_DEFAULT_REGION")
	}
	client := awss3.NewFromConfig(cfg, append([]func(*awss3.Options){func(o *awss3.Options) {
		o.UsePathStyle = p.PathStyle
		if p.Endpoint != "" {
			o.BaseEndpoint = aws.String(p.Endpoint)
			o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
			o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
			o.APIOptions = append(o.APIOptions, unsignAcceptEncoding)
		}
	}}, optFns...)...)
	return NewStore(client, Options{
		Bucket: p.Bucket,
		Prefix: p.Prefix,
		UseACL: p.UseACL,
	})
}

// unsignAcceptEncoding keeps Accept-Encoding out of the signature, since a proxy
// that rewrites it would break it: one middleware removes the header before
// signing and the other puts it back.
func unsignAcceptEncoding(stack *middleware.Stack) error {
	const header = "Accept-Encoding"
	if _, ok := stack.Finalize.Get("Signing"); !ok {
		return nil // a presigned URL, which has no Accept-Encoding
	}
	var value string // the stack belongs to one call, whose attempts are sequential
	remove := middleware.FinalizeMiddlewareFunc("origoRemoveAcceptEncoding", func(ctx context.Context, in middleware.FinalizeInput, next middleware.FinalizeHandler) (middleware.FinalizeOutput, middleware.Metadata, error) {
		if req, ok := in.Request.(*smithyhttp.Request); ok {
			value = req.Header.Get(header)
			req.Header.Del(header)
		}
		return next.HandleFinalize(ctx, in)
	})
	restore := middleware.FinalizeMiddlewareFunc("origoRestoreAcceptEncoding", func(ctx context.Context, in middleware.FinalizeInput, next middleware.FinalizeHandler) (middleware.FinalizeOutput, middleware.Metadata, error) {
		if req, ok := in.Request.(*smithyhttp.Request); ok && value != "" {
			req.Header.Set(header, value)
		}
		return next.HandleFinalize(ctx, in)
	})
	if err := stack.Finalize.Insert(remove, "Signing", middleware.Before); err != nil {
		return err
	}
	return stack.Finalize.Insert(restore, "Signing", middleware.After)
}

func (s *Store) fullKey(p string) string {
	if s.prefix == "" {
		return p
	}
	return s.prefix + "/" + p
}

func (s *Store) stripPrefix(key string) (string, bool) {
	if s.prefix == "" {
		return key, true
	}
	return strings.CutPrefix(key, s.prefix+"/")
}

func cannedACL(vis drive.Visibility) types.ObjectCannedACL {
	if vis == drive.Public {
		return types.ObjectCannedACLPublicRead
	}
	return types.ObjectCannedACLPrivate
}

func isNotFound(err error) bool {
	if err == nil || credentialsFailed(err) {
		return false
	}
	var noSuchKey *types.NoSuchKey
	if errors.As(err, &noSuchKey) {
		return true
	}
	var notFound *types.NotFound
	if errors.As(err, &notFound) {
		return true
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "NoSuchKey", "NotFound", "404":
			return true
		case "NoSuchBucket":
			// A 404 too, but a missing bucket is not a missing file: Delete
			// must not report success.
			return false
		}
	}
	var respErr *awshttp.ResponseError
	if errors.As(err, &respErr) && respErr.HTTPStatusCode() == http.StatusNotFound {
		return true
	}
	return false
}

func wrapErr(kind error, op, p, msg string, err error) error {
	return &drive.Error{Kind: kind, Op: op, Path: p, Detail: msg, Err: err}
}

// requestErr wraps a failed request to the service. The SDK's own text holds the
// endpoint, so the detail says only what kind of failure it is.
func requestErr(op, p, msg string, err error) error {
	return wrapErr(nil, op, p, msg+": "+reason(err), err)
}

func reason(err error) string {
	status := 0
	if re, ok := errors.AsType[*smithyhttp.ResponseError](err); ok {
		status = re.HTTPStatusCode()
	}
	apiErr, isAPI := errors.AsType[smithy.APIError](err)
	_, notSent := errors.AsType[*smithyhttp.RequestSendError](err)
	_, notResolved := errors.AsType[*net.DNSError](err)
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case credentialsFailed(err):
		return "no usable AWS credentials: set AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY, or check the profile or role"
	case errors.Is(err, context.DeadlineExceeded):
		return "timed out"
	// The code comes from the service: only a plain word goes to the log.
	case isAPI && errorCode.MatchString(apiErr.ErrorCode()):
		return fmt.Sprintf("%s (%d)", apiErr.ErrorCode(), status)
	case status != 0:
		return fmt.Sprintf("unexpected response (%d)", status)
	case notResolved:
		return "cannot find the host of the service: check the endpoint, and set path_style=true if the bucket is not a subdomain of it"
	case notSent:
		return "cannot reach the service"
	default:
		return "the request could not be made"
	}
}

var errorCode = regexp.MustCompile(`^[A-Za-z0-9]{1,64}$`)

// credentialsFailed reports whether the SDK found no usable keys. It has no type
// for that, and the cause may be a response of another service, such as STS.
func credentialsFailed(err error) bool {
	op, ok := errors.AsType[*smithy.OperationError](err)
	return ok && op.Err != nil && strings.HasPrefix(op.Err.Error(), "get identity: ")
}

// Put implements drive.Store. Small payloads (up to PartSize) are sent with a
// single PutObject call; larger streams switch automatically to S3 multipart
// upload with bounded memory and abort on error or MaxBytes overflow.
func (s *Store) Put(ctx context.Context, p string, r io.Reader, opts drive.PutOptions) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	key := s.fullKey(p)

	// Read one byte past what fits in a single request (or past MaxBytes, when
	// smaller), to tell whether the stream goes beyond it.
	limit := s.partSize
	if opts.MaxBytes > 0 && opts.MaxBytes < limit {
		limit = opts.MaxBytes
	}
	buf := make([]byte, limit+1)
	n, _, err := fill(r, buf)
	if err != nil {
		return wrapErr(nil, "put", p, "read stream", err)
	}
	if opts.MaxBytes > 0 && int64(n) > opts.MaxBytes {
		return wrapErr(drive.ErrFileTooLarge, "put", p, "file exceeds maximum allowed bytes", nil)
	}
	if int64(n) <= s.partSize {
		return s.putSingle(ctx, p, key, buf[:n], opts)
	}
	return s.putMultipart(ctx, p, key, buf[:s.partSize], buf[s.partSize], r, opts)
}

// fill reads until buf is full or r ends. Unlike io.ReadFull it tells a clean
// end from a reader's own io.ErrUnexpectedEOF, such as a cut off request body,
// which must not be stored as a whole file.
func fill(r io.Reader, buf []byte) (n int, eof bool, err error) {
	for n < len(buf) {
		m, err := r.Read(buf[n:])
		n += m
		if err == io.EOF {
			return n, true, nil
		}
		if err != nil {
			return n, false, err
		}
	}
	return n, false, nil
}

func (s *Store) putSingle(ctx context.Context, p, key string, data []byte, opts drive.PutOptions) error {
	in := &awss3.PutObjectInput{
		Bucket:        aws.String(s.bucket),
		Key:           aws.String(key),
		Body:          bytes.NewReader(data),
		ContentLength: aws.Int64(int64(len(data))),
	}
	if opts.ContentType != "" {
		in.ContentType = aws.String(opts.ContentType)
	}
	if s.useACL {
		in.ACL = cannedACL(opts.Visibility)
	}
	if _, err := s.client.PutObject(ctx, in); err != nil {
		return requestErr("put", p, "s3 put object", err)
	}
	return nil
}

func (s *Store) putMultipart(ctx context.Context, p, key string, firstPart []byte, carry byte, r io.Reader, opts drive.PutOptions) error {
	createIn := &awss3.CreateMultipartUploadInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
	}
	if opts.ContentType != "" {
		createIn.ContentType = aws.String(opts.ContentType)
	}
	if s.useACL {
		createIn.ACL = cannedACL(opts.Visibility)
	}
	created, err := s.client.CreateMultipartUpload(ctx, createIn)
	if err != nil {
		return requestErr("put", p, "s3 create multipart upload", err)
	}
	uploadID := aws.ToString(created.UploadId)
	if uploadID == "" {
		return wrapErr(nil, "put", p, "s3 returned empty multipart upload ID", nil)
	}

	abort := func() {
		abortCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), abortTimeout)
		defer cancel()
		_, _ = s.client.AbortMultipartUpload(abortCtx, &awss3.AbortMultipartUploadInput{
			Bucket:   aws.String(s.bucket),
			Key:      aws.String(key),
			UploadId: aws.String(uploadID),
		})
	}

	var completed []types.CompletedPart
	var total int64
	var partNum int32 = 1

	uploadChunk := func(chunk []byte) error {
		if int(partNum) > maxMultipartParts {
			return wrapErr(nil, "put", p, "s3 multipart upload exceeded 10000 parts", nil)
		}
		if opts.MaxBytes > 0 && total+int64(len(chunk)) > opts.MaxBytes {
			return wrapErr(drive.ErrFileTooLarge, "put", p, "file exceeds maximum allowed bytes", nil)
		}
		out, err := s.client.UploadPart(ctx, &awss3.UploadPartInput{
			Bucket:        aws.String(s.bucket),
			Key:           aws.String(key),
			UploadId:      aws.String(uploadID),
			PartNumber:    aws.Int32(partNum),
			Body:          bytes.NewReader(chunk),
			ContentLength: aws.Int64(int64(len(chunk))),
		})
		if err != nil {
			return requestErr("put", p, "s3 upload part", err)
		}
		completed = append(completed, types.CompletedPart{
			ETag:       out.ETag,
			PartNumber: aws.Int32(partNum),
		})
		total += int64(len(chunk))
		partNum++
		return nil
	}

	if err := uploadChunk(firstPart); err != nil {
		abort()
		return err
	}

	// Re-prepend the lookahead byte already read into buf[partSize].
	src := io.MultiReader(bytes.NewReader([]byte{carry}), r)
	chunkBuf := make([]byte, s.partSize)
	for eof := false; !eof; {
		n, end, readErr := fill(src, chunkBuf)
		eof = end
		if readErr != nil {
			abort()
			return wrapErr(nil, "put", p, "read stream", readErr)
		}
		if n > 0 {
			if err := uploadChunk(chunkBuf[:n]); err != nil {
				abort()
				return err
			}
		}
	}

	_, err = s.client.CompleteMultipartUpload(ctx, &awss3.CompleteMultipartUploadInput{
		Bucket:   aws.String(s.bucket),
		Key:      aws.String(key),
		UploadId: aws.String(uploadID),
		MultipartUpload: &types.CompletedMultipartUpload{
			Parts: completed,
		},
	})
	if err != nil {
		abort()
		return requestErr("put", p, "s3 complete multipart upload", err)
	}
	return nil
}

// Open implements drive.Store.
func (s *Store) Open(ctx context.Context, p string) (io.ReadCloser, drive.FileInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, drive.FileInfo{}, err
	}
	key := s.fullKey(p)
	out, err := s.client.GetObject(ctx, &awss3.GetObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		if isNotFound(err) {
			return nil, drive.FileInfo{}, wrapErr(drive.ErrNotFound, "open", p, "", err)
		}
		return nil, drive.FileInfo{}, requestErr("open", p, "s3 get object", err)
	}
	vis := drive.Private
	if s.useACL {
		v, err := s.objectVisibility(ctx, p, key)
		if err != nil {
			_ = out.Body.Close()
			return nil, drive.FileInfo{}, err
		}
		vis = v
	}
	info := drive.FileInfo{
		Path:        p,
		Size:        aws.ToInt64(out.ContentLength),
		ContentType: contentTypeOrDefault(out.ContentType),
		ModTime:     aws.ToTime(out.LastModified).UTC(),
		Visibility:  vis,
	}
	return out.Body, info, nil
}

// Stat implements drive.Store.
func (s *Store) Stat(ctx context.Context, p string) (drive.FileInfo, error) {
	if err := ctx.Err(); err != nil {
		return drive.FileInfo{}, err
	}
	key := s.fullKey(p)
	out, err := s.client.HeadObject(ctx, &awss3.HeadObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		if isNotFound(err) {
			return drive.FileInfo{}, wrapErr(drive.ErrNotFound, "stat", p, "", err)
		}
		return drive.FileInfo{}, requestErr("stat", p, "s3 head object", err)
	}
	vis := drive.Private
	if s.useACL {
		v, err := s.objectVisibility(ctx, p, key)
		if err != nil {
			return drive.FileInfo{}, err
		}
		vis = v
	}
	return drive.FileInfo{
		Path:        p,
		Size:        aws.ToInt64(out.ContentLength),
		ContentType: contentTypeOrDefault(out.ContentType),
		ModTime:     aws.ToTime(out.LastModified).UTC(),
		Visibility:  vis,
	}, nil
}

func (s *Store) objectVisibility(ctx context.Context, p, key string) (drive.Visibility, error) {
	out, err := s.client.GetObjectAcl(ctx, &awss3.GetObjectAclInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		if isNotFound(err) {
			return "", wrapErr(drive.ErrNotFound, "stat", p, "", err)
		}
		return "", requestErr("stat", p, "s3 get object acl", err)
	}
	for _, g := range out.Grants {
		if g.Grantee != nil && aws.ToString(g.Grantee.URI) == allUsersACLURI {
			if g.Permission == types.PermissionRead || g.Permission == types.PermissionFullControl {
				return drive.Public, nil
			}
		}
	}
	return drive.Private, nil
}

// Delete implements drive.Store. Missing objects are ignored.
func (s *Store) Delete(ctx context.Context, p string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := s.client.DeleteObject(ctx, &awss3.DeleteObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(s.fullKey(p)),
	})
	if err != nil && !isNotFound(err) {
		return requestErr("delete", p, "s3 delete object", err)
	}
	return nil
}

// List implements drive.Store, paginating through ListObjectsV2.
func (s *Store) List(ctx context.Context, prefix string, recursive bool) ([]drive.FileInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var s3Prefix string
	switch {
	case s.prefix != "" && prefix != "":
		s3Prefix = s.prefix + "/" + prefix + "/"
	case s.prefix != "":
		s3Prefix = s.prefix + "/"
	case prefix != "":
		s3Prefix = prefix + "/"
	}

	var out []drive.FileInfo
	var token *string
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		in := &awss3.ListObjectsV2Input{
			Bucket:            aws.String(s.bucket),
			ContinuationToken: token,
		}
		if s3Prefix != "" {
			in.Prefix = aws.String(s3Prefix)
		}
		if !recursive {
			in.Delimiter = aws.String("/")
		}
		resp, err := s.client.ListObjectsV2(ctx, in)
		if err != nil {
			return nil, requestErr("list", prefix, "s3 list objects", err)
		}
		for _, obj := range resp.Contents {
			key := aws.ToString(obj.Key)
			if key == "" || strings.HasSuffix(key, "/") {
				continue
			}
			rel, ok := s.stripPrefix(key)
			if !ok || rel == "" {
				continue
			}
			out = append(out, drive.FileInfo{
				Path:       rel,
				Size:       aws.ToInt64(obj.Size),
				ModTime:    aws.ToTime(obj.LastModified).UTC(),
				Visibility: drive.Private,
			})
		}
		if !aws.ToBool(resp.IsTruncated) {
			break
		}
		if aws.ToString(resp.NextContinuationToken) == "" {
			return nil, wrapErr(nil, "list", prefix, "s3 truncated a listing without a continuation token", nil)
		}
		token = resp.NextContinuationToken
	}
	slices.SortFunc(out, func(a, b drive.FileInfo) int { return strings.Compare(a.Path, b.Path) })
	return out, nil
}

// SetVisibility implements drive.Store. It requires Options.UseACL (or acl=true
// in DRIVE_URL); otherwise it returns drive.ErrUnsupported.
func (s *Store) SetVisibility(ctx context.Context, p string, vis drive.Visibility) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !s.useACL {
		return wrapErr(drive.ErrUnsupported, "visibility", p, "bucket ACLs are disabled; set acl=true or Options.UseACL", nil)
	}
	_, err := s.client.PutObjectAcl(ctx, &awss3.PutObjectAclInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(s.fullKey(p)),
		ACL:    cannedACL(vis),
	})
	if err != nil {
		if isNotFound(err) {
			return wrapErr(drive.ErrNotFound, "visibility", p, "", err)
		}
		return requestErr("visibility", p, "s3 put object acl", err)
	}
	return nil
}

// TemporaryURL implements drive.Signer using S3 SigV4 presigned GET URLs.
func (s *Store) TemporaryURL(ctx context.Context, p string, ttl time.Duration, opts drive.URLOptions) (string, error) {
	if s.presign == nil {
		return "", wrapErr(drive.ErrUnsupported, "temporary_url", p, "presign client is not configured", nil)
	}
	ttl, ok := presignTTL(ttl)
	if !ok {
		return "", wrapErr(drive.ErrInvalidPath, "temporary_url", p, "ttl must be between 1 second and 7 days", nil)
	}
	in := &awss3.GetObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(s.fullKey(p)),
	}
	if opts.ContentType != "" {
		in.ResponseContentType = aws.String(opts.ContentType)
	}
	if opts.DownloadFilename != "" {
		safe := safeDownloadName(opts.DownloadFilename)
		if safe == "" {
			return "", wrapErr(drive.ErrInvalidPath, "temporary_url", p, "invalid download filename", nil)
		}
		in.ResponseContentDisposition = aws.String(`attachment; filename="` + safe + `"`)
	}
	req, err := s.presign.PresignGetObject(ctx, in, awss3.WithPresignExpires(ttl))
	if err != nil {
		return "", requestErr("temporary_url", p, "s3 presign get object", err)
	}
	return req.URL, nil
}

// TemporaryUploadURL implements drive.Signer using S3 SigV4 presigned PUT URLs.
func (s *Store) TemporaryUploadURL(ctx context.Context, p string, ttl time.Duration, opts drive.PutOptions) (drive.SignedUpload, error) {
	if s.presign == nil {
		return drive.SignedUpload{}, wrapErr(drive.ErrUnsupported, "temporary_upload_url", p, "presign client is not configured", nil)
	}
	ttl, ok := presignTTL(ttl)
	if !ok {
		return drive.SignedUpload{}, wrapErr(drive.ErrInvalidPath, "temporary_upload_url", p, "ttl must be between 1 second and 7 days", nil)
	}
	// The signature can only hold the client to the Content-Type it declares.
	if len(opts.AllowedTypes) > 0 && !typeAllowed(opts.ContentType, opts.AllowedTypes) {
		return drive.SignedUpload{}, wrapErr(drive.ErrDisallowedType, "temporary_upload_url", p, "set an allowed content type to sign with WithAllowedTypes", nil)
	}
	in := &awss3.PutObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(s.fullKey(p)),
	}
	if opts.ContentType != "" {
		in.ContentType = aws.String(opts.ContentType)
	}
	if s.useACL && opts.Visibility != "" {
		in.ACL = cannedACL(opts.Visibility)
	}
	req, err := s.presign.PresignPutObject(ctx, in, awss3.WithPresignExpires(ttl))
	if err != nil {
		return drive.SignedUpload{}, requestErr("temporary_upload_url", p, "s3 presign put object", err)
	}
	var hdrs map[string]string
	for k, vals := range req.SignedHeader {
		if strings.EqualFold(k, "Host") || len(vals) == 0 {
			continue
		}
		if hdrs == nil {
			hdrs = make(map[string]string, len(req.SignedHeader))
		}
		hdrs[k] = strings.Join(vals, ", ")
	}
	return drive.SignedUpload{
		URL:       req.URL,
		Method:    req.Method,
		Headers:   hdrs,
		ExpiresAt: core.Now(ctx).UTC().Add(ttl),
	}, nil
}

// presignTTL truncates ttl to the whole seconds SigV4 expresses: less than one
// would sign a URL that S3 rejects.
func presignTTL(ttl time.Duration) (time.Duration, bool) {
	ttl = ttl.Truncate(time.Second)
	return ttl, ttl >= time.Second && ttl <= maxPresignTTL
}

// typeAllowed reports whether contentType matches an entry of allowed, either a
// media type or a "type/*" wildcard.
func typeAllowed(contentType string, allowed []string) bool {
	mt, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(allowed, func(want string) bool {
		want = strings.ToLower(strings.TrimSpace(want))
		if prefix, ok := strings.CutSuffix(want, "*"); ok && strings.HasSuffix(prefix, "/") {
			return strings.HasPrefix(mt, prefix)
		}
		return mt == want
	})
}

func contentTypeOrDefault(ct *string) string {
	if ct != nil && *ct != "" {
		return *ct
	}
	return "application/octet-stream"
}

func safeDownloadName(name string) string {
	safe := path.Base(strings.ReplaceAll(name, `\`, "/"))
	if safe == "" || safe == "." || safe == ".." || safe == "/" || strings.ContainsAny(safe, "\"\r\n") {
		return ""
	}
	for i := range len(safe) {
		if safe[i] < 0x20 || safe[i] == 0x7f {
			return ""
		}
	}
	return safe
}
