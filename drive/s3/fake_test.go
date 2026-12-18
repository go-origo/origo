package s3_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/go-origo/origo/drive/s3"
)

const allUsers = "http://acs.amazonaws.com/groups/global/AllUsers"

var (
	_ s3.API        = (*fake)(nil)
	_ s3.PresignAPI = (*fake)(nil)
)

type object struct {
	data        []byte
	contentType string
	acl         types.ObjectCannedACL
	mod         time.Time
}

type upload struct {
	object
	key   string
	parts map[int32][]byte
}

type call struct {
	op string
	in any
}

// fake is an in-memory S3. Like the real client it fails on a canceled ctx.
type fake struct {
	mu      sync.Mutex
	objects map[string]object // by key; tests use a single bucket
	uploads map[string]*upload
	nextID  int
	calls   []call
	expires time.Duration // of the last presign
	// hook may fail an operation before it has any effect.
	hook     func(op string, in any) error
	pageSize int
}

func newFake() *fake {
	return &fake{objects: map[string]object{}, uploads: map[string]*upload{}, pageSize: 1000}
}

// enter records the call and locks f; the caller unlocks unless it failed.
func (f *fake) enter(ctx context.Context, op string, in any) error {
	f.mu.Lock()
	f.calls = append(f.calls, call{op, in})
	err := ctx.Err()
	if err == nil && f.hook != nil {
		err = f.hook(op, in)
	}
	if err != nil {
		f.mu.Unlock()
	}
	return err
}

func (f *fake) count(op string) (n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if c.op == op {
			n++
		}
	}
	return n
}

// last returns the input of the latest call of op.
func last[T any](f *fake, op string) T {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range slices.Backward(f.calls) {
		if c.op == op {
			return c.in.(T)
		}
	}
	var zero T
	return zero
}

func (f *fake) set(key, data string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects[key] = object{data: []byte(data), mod: time.Now()}
}

func (f *fake) data(key string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o, ok := f.objects[key]
	return string(o.data), ok
}

func (f *fake) pending() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.uploads)
}

func (f *fake) PutObject(ctx context.Context, in *awss3.PutObjectInput, _ ...func(*awss3.Options)) (*awss3.PutObjectOutput, error) {
	if err := f.enter(ctx, "PutObject", in); err != nil {
		return nil, err
	}
	defer f.mu.Unlock()
	data, err := io.ReadAll(in.Body)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != aws.ToInt64(in.ContentLength) {
		return nil, fmt.Errorf("fake: ContentLength %d, body %d", aws.ToInt64(in.ContentLength), len(data))
	}
	f.objects[*in.Key] = object{data, aws.ToString(in.ContentType), in.ACL, time.Now()}
	return &awss3.PutObjectOutput{}, nil
}

func (f *fake) CreateMultipartUpload(ctx context.Context, in *awss3.CreateMultipartUploadInput, _ ...func(*awss3.Options)) (*awss3.CreateMultipartUploadOutput, error) {
	if err := f.enter(ctx, "CreateMultipartUpload", in); err != nil {
		return nil, err
	}
	defer f.mu.Unlock()
	f.nextID++
	id := fmt.Sprint("upload-", f.nextID)
	f.uploads[id] = &upload{
		object: object{contentType: aws.ToString(in.ContentType), acl: in.ACL},
		key:    *in.Key,
		parts:  map[int32][]byte{},
	}
	return &awss3.CreateMultipartUploadOutput{UploadId: &id}, nil
}

func (f *fake) UploadPart(ctx context.Context, in *awss3.UploadPartInput, _ ...func(*awss3.Options)) (*awss3.UploadPartOutput, error) {
	if err := f.enter(ctx, "UploadPart", in); err != nil {
		return nil, err
	}
	defer f.mu.Unlock()
	u := f.uploads[aws.ToString(in.UploadId)]
	if u == nil || u.key != *in.Key {
		return nil, &types.NoSuchUpload{}
	}
	data, err := io.ReadAll(in.Body)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != aws.ToInt64(in.ContentLength) {
		return nil, fmt.Errorf("fake: ContentLength %d, part %d", aws.ToInt64(in.ContentLength), len(data))
	}
	n := aws.ToInt32(in.PartNumber)
	if n < 1 || n > 10000 {
		return nil, fmt.Errorf("fake: part number %d", n)
	}
	u.parts[n] = data
	return &awss3.UploadPartOutput{ETag: aws.String(fmt.Sprint("etag-", n))}, nil
}

func (f *fake) CompleteMultipartUpload(ctx context.Context, in *awss3.CompleteMultipartUploadInput, _ ...func(*awss3.Options)) (*awss3.CompleteMultipartUploadOutput, error) {
	if err := f.enter(ctx, "CompleteMultipartUpload", in); err != nil {
		return nil, err
	}
	defer f.mu.Unlock()
	u := f.uploads[aws.ToString(in.UploadId)]
	if u == nil || u.key != *in.Key {
		return nil, &types.NoSuchUpload{}
	}
	o := u.object
	for i, p := range in.MultipartUpload.Parts {
		n := aws.ToInt32(p.PartNumber)
		if n != int32(i+1) || aws.ToString(p.ETag) != fmt.Sprint("etag-", n) || u.parts[n] == nil {
			return nil, fmt.Errorf("fake: invalid part %d", n)
		}
		o.data = append(o.data, u.parts[n]...)
	}
	o.mod = time.Now()
	f.objects[u.key] = o
	delete(f.uploads, *in.UploadId)
	return &awss3.CompleteMultipartUploadOutput{}, nil
}

func (f *fake) AbortMultipartUpload(ctx context.Context, in *awss3.AbortMultipartUploadInput, _ ...func(*awss3.Options)) (*awss3.AbortMultipartUploadOutput, error) {
	if err := f.enter(ctx, "AbortMultipartUpload", in); err != nil {
		return nil, err
	}
	defer f.mu.Unlock()
	delete(f.uploads, aws.ToString(in.UploadId))
	return &awss3.AbortMultipartUploadOutput{}, nil
}

func (f *fake) GetObject(ctx context.Context, in *awss3.GetObjectInput, _ ...func(*awss3.Options)) (*awss3.GetObjectOutput, error) {
	if err := f.enter(ctx, "GetObject", in); err != nil {
		return nil, err
	}
	defer f.mu.Unlock()
	o, ok := f.objects[*in.Key]
	if !ok {
		return nil, &types.NoSuchKey{}
	}
	return &awss3.GetObjectOutput{
		Body:          io.NopCloser(bytes.NewReader(bytes.Clone(o.data))),
		ContentLength: aws.Int64(int64(len(o.data))),
		ContentType:   &o.contentType,
		LastModified:  &o.mod,
	}, nil
}

func (f *fake) HeadObject(ctx context.Context, in *awss3.HeadObjectInput, _ ...func(*awss3.Options)) (*awss3.HeadObjectOutput, error) {
	if err := f.enter(ctx, "HeadObject", in); err != nil {
		return nil, err
	}
	defer f.mu.Unlock()
	o, ok := f.objects[*in.Key]
	if !ok {
		return nil, &types.NotFound{}
	}
	return &awss3.HeadObjectOutput{
		ContentLength: aws.Int64(int64(len(o.data))),
		ContentType:   &o.contentType,
		LastModified:  &o.mod,
	}, nil
}

func (f *fake) DeleteObject(ctx context.Context, in *awss3.DeleteObjectInput, _ ...func(*awss3.Options)) (*awss3.DeleteObjectOutput, error) {
	if err := f.enter(ctx, "DeleteObject", in); err != nil {
		return nil, err
	}
	defer f.mu.Unlock()
	delete(f.objects, *in.Key)
	return &awss3.DeleteObjectOutput{}, nil
}

func (f *fake) ListObjectsV2(ctx context.Context, in *awss3.ListObjectsV2Input, _ ...func(*awss3.Options)) (*awss3.ListObjectsV2Output, error) {
	if err := f.enter(ctx, "ListObjectsV2", in); err != nil {
		return nil, err
	}
	defer f.mu.Unlock()
	prefix, delim, after := aws.ToString(in.Prefix), aws.ToString(in.Delimiter), aws.ToString(in.ContinuationToken)
	limit := f.pageSize
	if in.MaxKeys != nil {
		limit = int(*in.MaxKeys)
	}
	out := &awss3.ListObjectsV2Output{IsTruncated: aws.Bool(false)}
	var n int
	var seen string // last key or common prefix of this page
	for _, key := range slices.Sorted(maps.Keys(f.objects)) {
		rest, ok := strings.CutPrefix(key, prefix)
		if !ok {
			continue
		}
		entry, common := key, false
		if delim != "" {
			if dir, _, found := strings.Cut(rest, delim); found {
				entry, common = prefix+dir+delim, true
			}
		}
		if entry <= after || entry == seen {
			continue
		}
		if n == limit {
			out.IsTruncated, out.NextContinuationToken = aws.Bool(true), aws.String(seen)
			break
		}
		n, seen = n+1, entry
		if common {
			out.CommonPrefixes = append(out.CommonPrefixes, types.CommonPrefix{Prefix: aws.String(entry)})
			continue
		}
		o := f.objects[key]
		out.Contents = append(out.Contents, types.Object{Key: aws.String(key), Size: aws.Int64(int64(len(o.data))), LastModified: &o.mod})
	}
	return out, nil
}

//lint:ignore ST1003 the AWS SDK's method name
func (f *fake) PutObjectAcl(ctx context.Context, in *awss3.PutObjectAclInput, _ ...func(*awss3.Options)) (*awss3.PutObjectAclOutput, error) { //nolint:staticcheck // the AWS SDK's method name
	if err := f.enter(ctx, "PutObjectAcl", in); err != nil {
		return nil, err
	}
	defer f.mu.Unlock()
	o, ok := f.objects[*in.Key]
	if !ok {
		return nil, &types.NoSuchKey{}
	}
	o.acl = in.ACL
	f.objects[*in.Key] = o
	return &awss3.PutObjectAclOutput{}, nil
}

//lint:ignore ST1003 the AWS SDK's method name
func (f *fake) GetObjectAcl(ctx context.Context, in *awss3.GetObjectAclInput, _ ...func(*awss3.Options)) (*awss3.GetObjectAclOutput, error) { //nolint:staticcheck // the AWS SDK's method name
	if err := f.enter(ctx, "GetObjectAcl", in); err != nil {
		return nil, err
	}
	defer f.mu.Unlock()
	o, ok := f.objects[*in.Key]
	if !ok {
		return nil, &types.NoSuchKey{}
	}
	out := &awss3.GetObjectAclOutput{}
	if o.acl == types.ObjectCannedACLPublicRead {
		out.Grants = []types.Grant{{Grantee: &types.Grantee{URI: aws.String(allUsers)}, Permission: types.PermissionRead}}
	}
	return out, nil
}

func (f *fake) presign(ctx context.Context, op string, in any, method, key string, headers http.Header, optFns []func(*awss3.PresignOptions)) (*v4.PresignedHTTPRequest, error) {
	if err := f.enter(ctx, op, in); err != nil {
		return nil, err
	}
	defer f.mu.Unlock()
	var o awss3.PresignOptions
	for _, fn := range optFns {
		fn(&o)
	}
	f.expires = o.Expires
	headers.Set("Host", "s3.invalid")
	return &v4.PresignedHTTPRequest{
		URL:          "https://s3.invalid/" + (&url.URL{Path: key}).EscapedPath() + "?X-Amz-Signature=fake",
		Method:       method,
		SignedHeader: headers,
	}, nil
}

func (f *fake) PresignGetObject(ctx context.Context, in *awss3.GetObjectInput, optFns ...func(*awss3.PresignOptions)) (*v4.PresignedHTTPRequest, error) {
	return f.presign(ctx, "PresignGetObject", in, http.MethodGet, *in.Key, http.Header{}, optFns)
}

func (f *fake) PresignPutObject(ctx context.Context, in *awss3.PutObjectInput, optFns ...func(*awss3.PresignOptions)) (*v4.PresignedHTTPRequest, error) {
	h := http.Header{}
	if in.ContentType != nil {
		h.Set("Content-Type", *in.ContentType)
	}
	if in.ACL != "" {
		h.Set("X-Amz-Acl", string(in.ACL))
	}
	return f.presign(ctx, "PresignPutObject", in, http.MethodPut, *in.Key, h, optFns)
}
