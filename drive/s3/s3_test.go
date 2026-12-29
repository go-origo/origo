package s3_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/drive"
	"github.com/go-origo/origo/drive/drivetest"
	"github.com/go-origo/origo/drive/s3"
	origotest "github.com/go-origo/origo/testing"
)

// newStore returns a store on a new fake, with 16-byte parts unless set.
func newStore(t *testing.T, opts s3.Options) (*s3.Store, *fake) {
	t.Helper()
	f := newFake()
	opts.Bucket = "bucket"
	if opts.PartSize == 0 {
		opts.PartSize = 16
	}
	if opts.PresignClient == nil {
		opts.PresignClient = f
	}
	s, err := s3.NewStore(f, opts)
	if err != nil {
		t.Fatal(err)
	}
	return s, f
}

func put(s *s3.Store, p, data string, opts drive.PutOptions) error {
	// The wrapper hides Len and Seek, as a network stream does.
	return s.Put(context.Background(), p, struct{ io.Reader }{strings.NewReader(data)}, opts)
}

func TestContract(t *testing.T) {
	for _, prefix := range []string{"", "tenant/a"} {
		t.Run("prefix="+prefix, func(t *testing.T) {
			for _, useACL := range []bool{true, false} {
				s, _ := newStore(t, s3.Options{Prefix: prefix, UseACL: useACL})
				drivetest.Run(t, s)
			}
		})
	}
}

func TestNewStore(t *testing.T) {
	for name, opts := range map[string]s3.Options{
		"no bucket":         {},
		"blank bucket":      {Bucket: "  "},
		"prefix dot dot":    {Bucket: "b", Prefix: "a/.."},
		"prefix backslash":  {Bucket: "b", Prefix: `a\b`},
		"negative PartSize": {Bucket: "b", PartSize: -1},
	} {
		if s, err := s3.NewStore(newFake(), opts); err == nil || s != nil {
			t.Errorf("%s: NewStore = %v, %v", name, s, err)
		}
	}
	if _, err := s3.NewStore(nil, s3.Options{Bucket: "b"}); err == nil {
		t.Error("nil client accepted")
	}
	// Slashes around the prefix are trimmed, and PartSize defaults to 5 MiB.
	f := newFake()
	s, err := s3.NewStore(f, s3.Options{Bucket: " b ", Prefix: "/a/b/"})
	if err != nil {
		t.Fatal(err)
	}
	if err := put(s, "k", strings.Repeat("x", int(s3.DefaultPartSize)), drive.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	if f.count("PutObject") != 1 || f.count("CreateMultipartUpload") != 0 {
		t.Error("DefaultPartSize bytes did not go in one PutObject")
	}
	in := last[*awss3.PutObjectInput](f, "PutObject")
	if *in.Bucket != "b" || *in.Key != "a/b/k" || in.ContentType != nil || in.ACL != "" {
		t.Errorf("PutObject input = %q %q %v %q", *in.Bucket, *in.Key, in.ContentType, in.ACL)
	}
}

func TestPutSizes(t *testing.T) {
	for _, tc := range []struct {
		size, parts int
		max         int64
		tooLarge    bool
	}{
		{size: 0}, {size: 5}, {size: 16},
		{size: 17, parts: 2}, {size: 32, parts: 2}, {size: 33, parts: 3}, {size: 48, parts: 3}, {size: 50, parts: 4},
		{size: 0, max: 8}, {size: 8, max: 8}, {size: 9, max: 8, tooLarge: true}, {size: 100, max: 8, tooLarge: true},
		{size: 16, max: 16}, {size: 17, max: 16, tooLarge: true},
		{size: 16, max: 20}, {size: 17, max: 20, parts: 2}, {size: 20, max: 20, parts: 2}, {size: 21, max: 20, tooLarge: true},
		{size: 40, max: 40, parts: 3}, {size: 41, max: 40, tooLarge: true}, {size: 100, max: 50, tooLarge: true},
		{size: 16, max: 15, tooLarge: true},
	} {
		s, f := newStore(t, s3.Options{UseACL: true})
		data := strings.Repeat("0123456789", 10)[:tc.size]
		err := put(s, "f", data, drive.PutOptions{MaxBytes: tc.max, ContentType: "text/plain", Visibility: drive.Public})
		got, stored := f.data("f")
		if tc.tooLarge {
			if !errors.Is(err, drive.ErrFileTooLarge) || stored || f.pending() != 0 {
				t.Errorf("%+v: err %v, stored %v, pending %d", tc, err, stored, f.pending())
			}
			continue
		}
		if err != nil || got != data || f.pending() != 0 {
			t.Errorf("%+v: err %v, stored %q, pending %d", tc, err, got, f.pending())
		}
		if f.count("UploadPart") != tc.parts || (f.count("PutObject") == 1) != (tc.parts == 0) {
			t.Errorf("%+v: %d parts, %d PutObject", tc, f.count("UploadPart"), f.count("PutObject"))
		}
		f.mu.Lock()
		o := f.objects["f"]
		f.mu.Unlock()
		if o.contentType != "text/plain" || o.acl != types.ObjectCannedACLPublicRead {
			t.Errorf("%+v: content type %q, acl %q", tc, o.contentType, o.acl)
		}
	}
}

// failAfter returns data, then err.
func failAfter(data string, err error) io.Reader {
	return io.MultiReader(strings.NewReader(data), iotest.ErrReader(err))
}

// A source that fails mid-stream must never leave a truncated object, also when
// it fails with io.ErrUnexpectedEOF as a cut off HTTP request body does.
func TestPutReadError(t *testing.T) {
	boom := errors.New("boom")
	for _, cause := range []error{boom, io.ErrUnexpectedEOF} {
		for _, size := range []int{0, 5, 16, 17, 20, 32, 40} {
			for _, max := range []int64{0, 10, 100} {
				if max == 10 && size > 10 {
					continue // fails as too large before the error
				}
				s, f := newStore(t, s3.Options{})
				err := s.Put(t.Context(), "f", failAfter(strings.Repeat("x", size), cause), drive.PutOptions{MaxBytes: max})
				_, stored := f.data("f")
				if !errors.Is(err, cause) || stored || f.pending() != 0 {
					t.Errorf("size %d max %d %v: err %v, stored %v, pending %d", size, max, cause, err, stored, f.pending())
				}
			}
		}
	}
}

func TestPutShortReads(t *testing.T) {
	s, f := newStore(t, s3.Options{})
	data := strings.Repeat("abc", 15)
	if err := s.Put(t.Context(), "f", iotest.OneByteReader(strings.NewReader(data)), drive.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.data("f"); got != data || f.count("UploadPart") != 3 {
		t.Errorf("stored %q in %d parts", got, f.count("UploadPart"))
	}
	if err := s.Put(t.Context(), "g", iotest.DataErrReader(strings.NewReader(data)), drive.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.data("g"); got != data {
		t.Errorf("data with EOF: stored %q", got)
	}
}

func TestPutS3Errors(t *testing.T) {
	boom := errors.New("boom")
	for name, tc := range map[string]struct {
		op    string
		nth   int
		size  int
		abort int
	}{
		"put object":  {op: "PutObject", nth: 1, size: 3},
		"create":      {op: "CreateMultipartUpload", nth: 1, size: 40},
		"first part":  {op: "UploadPart", nth: 1, size: 40, abort: 1},
		"second part": {op: "UploadPart", nth: 2, size: 40, abort: 1},
		"last part":   {op: "UploadPart", nth: 3, size: 40, abort: 1},
		"complete":    {op: "CompleteMultipartUpload", nth: 1, size: 40, abort: 1},
	} {
		t.Run(name, func(t *testing.T) {
			s, f := newStore(t, s3.Options{})
			n := 0
			f.hook = func(op string, _ any) error {
				if op == tc.op {
					if n++; n == tc.nth {
						return boom
					}
				}
				return nil
			}
			err := put(s, "f", strings.Repeat("x", tc.size), drive.PutOptions{})
			if _, stored := f.data("f"); !errors.Is(err, boom) || stored {
				t.Errorf("err %v, stored %v", err, stored)
			}
			if f.count("AbortMultipartUpload") != tc.abort || f.pending() != 0 {
				t.Errorf("%d aborts, %d pending", f.count("AbortMultipartUpload"), f.pending())
			}
		})
	}
}

type noUploadID struct{ *fake }

func (noUploadID) CreateMultipartUpload(context.Context, *awss3.CreateMultipartUploadInput, ...func(*awss3.Options)) (*awss3.CreateMultipartUploadOutput, error) {
	return &awss3.CreateMultipartUploadOutput{}, nil
}

func TestPutEmptyUploadID(t *testing.T) {
	f := newFake()
	s, err := s3.NewStore(noUploadID{f}, s3.Options{Bucket: "b", PartSize: 4})
	if err != nil {
		t.Fatal(err)
	}
	if err := put(s, "f", "123456", drive.PutOptions{}); err == nil || f.count("UploadPart") != 0 {
		t.Errorf("Put = %v", err)
	}
}

func TestPutPartLimit(t *testing.T) {
	s, f := newStore(t, s3.Options{PartSize: 1})
	if err := put(s, "max", strings.Repeat("x", 10000), drive.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	err := put(s, "over", strings.Repeat("x", 10001), drive.PutOptions{})
	if _, stored := f.data("over"); err == nil || stored || f.pending() != 0 {
		t.Errorf("Put of 10001 parts = %v, stored %v, pending %d", err, stored, f.pending())
	}
}

// A canceled upload is still aborted, on a ctx that is not canceled.
func TestPutCanceled(t *testing.T) {
	s, f := newStore(t, s3.Options{})
	ctx, cancel := context.WithCancel(t.Context())
	f.hook = func(op string, _ any) error {
		if op == "UploadPart" {
			cancel() // the part in flight succeeds, the next one fails
		}
		return nil
	}
	err := s.Put(ctx, "f", strings.NewReader(strings.Repeat("x", 40)), drive.PutOptions{})
	if !errors.Is(err, context.Canceled) || f.pending() != 0 || f.count("AbortMultipartUpload") != 1 {
		t.Errorf("Put = %v, pending %d", err, f.pending())
	}

	calls := len(f.calls)
	for name, op := range map[string]func() error{
		"put":        func() error { return s.Put(ctx, "f", strings.NewReader("x"), drive.PutOptions{}) },
		"open":       func() error { _, _, err := s.Open(ctx, "f"); return err },
		"stat":       func() error { _, err := s.Stat(ctx, "f"); return err },
		"delete":     func() error { return s.Delete(ctx, "f") },
		"list":       func() error { _, err := s.List(ctx, "", true); return err },
		"visibility": func() error { return s.SetVisibility(ctx, "f", drive.Public) },
	} {
		if err := op(); !errors.Is(err, context.Canceled) {
			t.Errorf("%s on a canceled ctx = %v", name, err)
		}
	}
	if len(f.calls) != calls {
		t.Error("a canceled ctx reached S3")
	}
}

func TestOpenAndStat(t *testing.T) {
	s, f := newStore(t, s3.Options{Prefix: "p"})
	if err := put(s, "f", "hello", drive.PutOptions{ContentType: "text/plain", Visibility: drive.Public}); err != nil {
		t.Fatal(err)
	}
	f.set("p/raw", "x") // written by another program, without a content type
	for path, ct := range map[string]string{"f": "text/plain", "raw": "application/octet-stream"} {
		r, info, err := s.Open(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(r)
		_ = r.Close()
		stat, err := s.Stat(t.Context(), path)
		if err != nil || stat != info {
			t.Errorf("Stat = %+v, %v, Open = %+v", stat, err, info)
		}
		if info.Path != path || info.ContentType != ct || info.Size != int64(len(data)) ||
			info.Visibility != drive.Private || info.ModTime.Location() != time.UTC {
			t.Errorf("Open(%q) = %+v", path, info)
		}
	}
	if f.count("GetObjectAcl") != 0 {
		t.Error("GetObjectAcl called without UseACL")
	}
}

func responseError(status int, err error) error {
	return &awshttp.ResponseError{ResponseError: &smithyhttp.ResponseError{
		Response: &smithyhttp.Response{Response: &http.Response{StatusCode: status}}, Err: err,
	}}
}

func TestErrorMapping(t *testing.T) {
	for name, tc := range map[string]struct {
		err      error
		notFound bool
	}{
		"NoSuchKey":     {&types.NoSuchKey{}, true},
		"NotFound":      {&types.NotFound{}, true},
		"generic":       {&smithy.GenericAPIError{Code: "NoSuchKey"}, true},
		"generic 404":   {&smithy.GenericAPIError{Code: "404"}, true},
		"HTTP 404":      {responseError(404, errors.New("x")), true},
		"HTTP 403":      {responseError(403, errors.New("x")), false},
		"AccessDenied":  {&smithy.GenericAPIError{Code: "AccessDenied"}, false},
		"NoSuchBucket":  {responseError(404, &types.NoSuchBucket{}), false},
		"generic error": {errors.New("boom"), false},
	} {
		t.Run(name, func(t *testing.T) {
			s, f := newStore(t, s3.Options{UseACL: true})
			f.hook = func(string, any) error { return tc.err }
			ops := map[string]func() error{
				"open":       func() error { _, _, err := s.Open(t.Context(), "f"); return err },
				"stat":       func() error { _, err := s.Stat(t.Context(), "f"); return err },
				"visibility": func() error { return s.SetVisibility(t.Context(), "f", drive.Public) },
			}
			for op, run := range ops {
				err := run()
				if !errors.Is(err, tc.err) || errors.Is(err, drive.ErrNotFound) != tc.notFound || errors.Is(err, fs.ErrNotExist) != tc.notFound {
					t.Errorf("%s = %v, want not found %v", op, err, tc.notFound)
				}
			}
			// Deleting a missing object succeeds; any other failure shows.
			if err := s.Delete(t.Context(), "f"); (err == nil) != tc.notFound {
				t.Errorf("delete = %v", err)
			}
			if _, err := s.List(t.Context(), "", true); !errors.Is(err, tc.err) {
				t.Errorf("list = %v", err)
			}
		})
	}
}

func TestDeleteMissing(t *testing.T) {
	s, _ := newStore(t, s3.Options{})
	if err := s.Delete(t.Context(), "missing"); err != nil {
		t.Fatal(err)
	}
}

type closeCounter struct {
	*fake
	closed *int
}

func (c closeCounter) Close() error { *c.closed++; return nil }

func (c closeCounter) GetObject(context.Context, *awss3.GetObjectInput, ...func(*awss3.Options)) (*awss3.GetObjectOutput, error) {
	return &awss3.GetObjectOutput{Body: struct {
		io.Reader
		io.Closer
	}{strings.NewReader("x"), c}}, nil
}

func TestOpenClosesBodyOnACLError(t *testing.T) {
	var closed int
	s, err := s3.NewStore(closeCounter{newFake(), &closed}, s3.Options{Bucket: "b", UseACL: true})
	if err != nil {
		t.Fatal(err)
	}
	// The fake holds no object, so reading its ACL fails.
	if _, _, err := s.Open(t.Context(), "f"); !errors.Is(err, drive.ErrNotFound) || closed != 1 {
		t.Errorf("Open = %v, closed %d times", err, closed)
	}
}

func TestACL(t *testing.T) {
	t.Run("off", func(t *testing.T) {
		s, f := newStore(t, s3.Options{})
		for _, size := range []int{1, 40} {
			if err := put(s, "f", strings.Repeat("x", size), drive.PutOptions{Visibility: drive.Public}); err != nil {
				t.Fatal(err)
			}
		}
		if acl := last[*awss3.PutObjectInput](f, "PutObject").ACL; acl != "" {
			t.Errorf("PutObject ACL = %q", acl)
		}
		if acl := last[*awss3.CreateMultipartUploadInput](f, "CreateMultipartUpload").ACL; acl != "" {
			t.Errorf("multipart ACL = %q", acl)
		}
		if err := s.SetVisibility(t.Context(), "f", drive.Public); !errors.Is(err, drive.ErrUnsupported) {
			t.Errorf("SetVisibility = %v", err)
		}
		if _, err := s.Stat(t.Context(), "f"); err != nil {
			t.Fatal(err)
		}
		if f.count("PutObjectAcl")+f.count("GetObjectAcl") != 0 {
			t.Error("ACL calls without UseACL")
		}
	})
	t.Run("on", func(t *testing.T) {
		s, f := newStore(t, s3.Options{UseACL: true})
		for vis, want := range map[drive.Visibility]types.ObjectCannedACL{
			drive.Public: types.ObjectCannedACLPublicRead, drive.Private: types.ObjectCannedACLPrivate, "": types.ObjectCannedACLPrivate,
		} {
			if err := put(s, "f", "x", drive.PutOptions{Visibility: vis}); err != nil {
				t.Fatal(err)
			}
			if acl := last[*awss3.PutObjectInput](f, "PutObject").ACL; acl != want {
				t.Errorf("Put %q ACL = %q", vis, acl)
			}
		}
		for _, vis := range []drive.Visibility{drive.Public, drive.Private} {
			if err := s.SetVisibility(t.Context(), "f", vis); err != nil {
				t.Fatal(err)
			}
			info, err := s.Stat(t.Context(), "f")
			if err != nil || info.Visibility != vis {
				t.Errorf("Stat = %+v, %v, want %q", info, err, vis)
			}
			r, info, err := s.Open(t.Context(), "f")
			if err != nil || info.Visibility != vis {
				t.Fatalf("Open = %+v, %v, want %q", info, err, vis)
			}
			_ = r.Close()
		}
		if err := s.SetVisibility(t.Context(), "missing", drive.Public); !errors.Is(err, drive.ErrNotFound) {
			t.Errorf("SetVisibility of a missing key = %v", err)
		}
		f.hook = func(op string, _ any) error {
			if op == "GetObjectAcl" {
				return errors.New("denied")
			}
			return nil
		}
		if _, err := s.Stat(t.Context(), "f"); err == nil || errors.Is(err, drive.ErrNotFound) {
			t.Errorf("Stat with a failing GetObjectAcl = %v", err)
		}
	})
}

type grants struct {
	*fake
	list []types.Grant
}

//lint:ignore ST1003 the AWS SDK's method name
func (g grants) GetObjectAcl(context.Context, *awss3.GetObjectAclInput, ...func(*awss3.Options)) (*awss3.GetObjectAclOutput, error) { //nolint:staticcheck // the AWS SDK's method name
	return &awss3.GetObjectAclOutput{Grants: g.list}, nil
}

func TestGrants(t *testing.T) {
	everyone := &types.Grantee{URI: aws.String(allUsers)}
	for name, tc := range map[string]struct {
		grant types.Grant
		want  drive.Visibility
	}{
		"read":         {types.Grant{Grantee: everyone, Permission: types.PermissionRead}, drive.Public},
		"full control": {types.Grant{Grantee: everyone, Permission: types.PermissionFullControl}, drive.Public},
		"write only":   {types.Grant{Grantee: everyone, Permission: types.PermissionWrite}, drive.Private},
		"owner":        {types.Grant{Grantee: &types.Grantee{ID: aws.String("me")}, Permission: types.PermissionFullControl}, drive.Private},
		"no grantee":   {types.Grant{Permission: types.PermissionRead}, drive.Private},
	} {
		f := newFake()
		f.set("f", "x")
		s, err := s3.NewStore(grants{f, []types.Grant{tc.grant}}, s3.Options{Bucket: "b", UseACL: true})
		if err != nil {
			t.Fatal(err)
		}
		if info, err := s.Stat(t.Context(), "f"); err != nil || info.Visibility != tc.want {
			t.Errorf("%s: %+v, %v", name, info, err)
		}
	}
}

func TestList(t *testing.T) {
	for _, prefix := range []string{"", "tenant/a"} {
		t.Run("prefix="+prefix, func(t *testing.T) {
			s, f := newStore(t, s3.Options{Prefix: prefix})
			f.pageSize = 2
			at := filepath.ToSlash(prefix)
			if at != "" {
				at += "/"
				// Keys outside the prefix never show.
				for _, k := range []string{"tenant/ab/secret", "tenant/a", "tenant/b/secret", "secret"} {
					f.set(k, "x")
				}
			}
			for _, k := range []string{"z", "b", "a", "dir/2", "dir/1", "dir/sub/3", "dir-x", "dir/", "marker/"} {
				f.set(at+k, k)
			}
			for _, tc := range []struct {
				prefix    string
				recursive bool
				want      []string
			}{
				{"", false, []string{"a", "b", "dir-x", "z"}},
				{"", true, []string{"a", "b", "dir-x", "dir/1", "dir/2", "dir/sub/3", "z"}},
				{"dir", false, []string{"dir/1", "dir/2"}},
				{"dir", true, []string{"dir/1", "dir/2", "dir/sub/3"}},
				{"dir/sub", false, []string{"dir/sub/3"}},
				{"di", true, nil},
				{"marker", true, nil},
			} {
				files, err := s.List(t.Context(), tc.prefix, tc.recursive)
				if err != nil {
					t.Fatal(err)
				}
				var got []string
				for _, fi := range files {
					got = append(got, fi.Path)
					if fi.Size != int64(len(fi.Path)) || fi.Visibility != drive.Private || fi.ModTime.IsZero() {
						t.Errorf("entry %+v", fi)
					}
				}
				if !slices.Equal(got, tc.want) {
					t.Errorf("List(%q, %v) = %q, want %q", tc.prefix, tc.recursive, got, tc.want)
				}
			}
			if f.count("ListObjectsV2") < 10 {
				t.Errorf("only %d pages: pagination not exercised", f.count("ListObjectsV2"))
			}
		})
	}
}

type truncated struct{ *fake }

func (truncated) ListObjectsV2(context.Context, *awss3.ListObjectsV2Input, ...func(*awss3.Options)) (*awss3.ListObjectsV2Output, error) {
	return &awss3.ListObjectsV2Output{IsTruncated: aws.Bool(true), Contents: []types.Object{{Key: aws.String("a")}}}, nil
}

// A partial listing must not pass for a whole one: DeleteDirectory uses it.
func TestListTruncatedWithoutToken(t *testing.T) {
	s, err := s3.NewStore(truncated{newFake()}, s3.Options{Bucket: "b"})
	if err != nil {
		t.Fatal(err)
	}
	if files, err := s.List(t.Context(), "", true); err == nil {
		t.Errorf("List = %v, want an error", files)
	}
}

func TestListCanceledBetweenPages(t *testing.T) {
	s, f := newStore(t, s3.Options{})
	f.pageSize = 1
	f.set("a", "x")
	f.set("b", "x")
	ctx, cancel := context.WithCancel(t.Context())
	f.hook = func(string, any) error { cancel(); return nil }
	if files, err := s.List(ctx, "", true); !errors.Is(err, context.Canceled) || files != nil {
		t.Errorf("List = %v, %v", files, err)
	}
}

func TestTemporaryURL(t *testing.T) {
	s, f := newStore(t, s3.Options{Prefix: "p"})
	u, err := s.TemporaryURL(t.Context(), "dir/f.txt", time.Hour, drive.URLOptions{})
	if err != nil || !strings.HasPrefix(u, "https://s3.invalid/p/dir/f.txt?") || f.expires != time.Hour {
		t.Fatalf("TemporaryURL = %q, %v, expires %v", u, err, f.expires)
	}
	if in := last[*awss3.GetObjectInput](f, "PresignGetObject"); in.ResponseContentDisposition != nil || in.ResponseContentType != nil {
		t.Errorf("input = %+v", in)
	}
	for name, want := range map[string]string{
		"report.csv": `"report.csv"`, "a/b/c.txt": `"c.txt"`, `C:\dir\c.txt`: `"c.txt"`, "with space;x": `"with space;x"`,
		"/": `"f"`, "//": `"f"`, ".": `"f"`, "..": `"f"`, `a"b`: `"a_b"; filename*=UTF-8''a%22b`, "é.pdf": `"_.pdf"; filename*=UTF-8''%C3%A9.pdf`,
		"": "", "a\r\nb": "", "a\x00b": "", "a\x7fb": "",
	} {
		_, err := s.TemporaryURL(t.Context(), "f", time.Hour, drive.URLOptions{DownloadFilename: name, ContentType: "text/csv"})
		if name == "" {
			continue // no filename asked for
		}
		if want == "" {
			if !errors.Is(err, drive.ErrInvalidPath) {
				t.Errorf("filename %q = %v", name, err)
			}
			continue
		}
		in := last[*awss3.GetObjectInput](f, "PresignGetObject")
		if err != nil || aws.ToString(in.ResponseContentDisposition) != `attachment; filename=`+want || aws.ToString(in.ResponseContentType) != "text/csv" {
			t.Errorf("filename %q: %v, %q", name, err, aws.ToString(in.ResponseContentDisposition))
		}
	}
	if _, err := s.TemporaryURL(t.Context(), "f", time.Hour, drive.URLOptions{InlineFilename: "report.pdf"}); err != nil {
		t.Fatal(err)
	}
	if in := last[*awss3.GetObjectInput](f, "PresignGetObject"); aws.ToString(in.ResponseContentDisposition) != `inline; filename="report.pdf"` {
		t.Errorf("inline: %q", aws.ToString(in.ResponseContentDisposition))
	}
}

func TestSignerTTL(t *testing.T) {
	s, f := newStore(t, s3.Options{})
	for ttl, want := range map[time.Duration]time.Duration{
		-time.Second: 0, 0: 0, time.Nanosecond: 0, 999 * time.Millisecond: 0, 7*24*time.Hour + time.Second: 0,
		time.Second: time.Second, 1500 * time.Millisecond: time.Second, 7 * 24 * time.Hour: 7 * 24 * time.Hour,
	} {
		_, getErr := s.TemporaryURL(t.Context(), "f", ttl, drive.URLOptions{})
		getExpires := f.expires
		up, putErr := s.TemporaryUploadURL(t.Context(), "f", ttl, drive.PutOptions{})
		if want == 0 {
			if !errors.Is(getErr, drive.ErrInvalidPath) || !errors.Is(putErr, drive.ErrInvalidPath) {
				t.Errorf("ttl %v = %v, %v", ttl, getErr, putErr)
			}
			continue
		}
		if getErr != nil || putErr != nil || getExpires != want || f.expires != want {
			t.Errorf("ttl %v: %v, %v, expires %v and %v", ttl, getErr, putErr, getExpires, f.expires)
		}
		if d := time.Until(up.ExpiresAt); d > want || d < want-time.Minute {
			t.Errorf("ttl %v: ExpiresAt in %v", ttl, d)
		}
	}
}

func TestTemporaryUploadURL(t *testing.T) {
	for _, useACL := range []bool{false, true} {
		s, f := newStore(t, s3.Options{Prefix: "p", UseACL: useACL})
		up, err := s.TemporaryUploadURL(t.Context(), "f", time.Minute, drive.PutOptions{ContentType: "image/png", Visibility: drive.Public, MaxBytes: 10})
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]string{"Content-Type": "image/png"}
		if useACL {
			want["X-Amz-Acl"] = "public-read"
		}
		if up.Method != http.MethodPut || !strings.Contains(up.URL, "/p/f?") || len(up.Headers) != len(want) {
			t.Errorf("acl %v: %+v", useACL, up)
		}
		for k, v := range want {
			if up.Headers[k] != v {
				t.Errorf("acl %v: header %s = %q", useACL, k, up.Headers[k])
			}
		}
		if up, err = s.TemporaryUploadURL(t.Context(), "f", time.Minute, drive.PutOptions{}); err != nil || up.Headers != nil {
			t.Errorf("acl %v without options: %+v, %v", useACL, up, err)
		}
		if acl := last[*awss3.PutObjectInput](f, "PresignPutObject").ACL; acl != "" {
			t.Errorf("ACL without a visibility = %q", acl)
		}
	}
}

// A presigned PUT can only hold the client to the Content-Type it signs, so
// allowed types that it cannot enforce are refused.
func TestTemporaryUploadURLAllowedTypes(t *testing.T) {
	s, _ := newStore(t, s3.Options{})
	for _, tc := range []struct {
		contentType string
		allowed     []string
		ok          bool
	}{
		{"", []string{"image/png"}, false},
		{"text/html", []string{"image/*"}, false},
		{"imagex/png", []string{"image/*"}, false},
		{"not a type", []string{"image/*"}, false},
		{"image/png", []string{"text/plain", "IMAGE/PNG"}, true},
		{"image/png; a=b", []string{"image/*"}, true},
		{"text/html", nil, true},
	} {
		_, err := s.TemporaryUploadURL(t.Context(), "f", time.Minute, drive.PutOptions{ContentType: tc.contentType, AllowedTypes: tc.allowed})
		if (err == nil) != tc.ok || (err != nil && !errors.Is(err, drive.ErrDisallowedType)) {
			t.Errorf("%q allowed %q = %v", tc.contentType, tc.allowed, err)
		}
	}
}

func TestSignerErrors(t *testing.T) {
	s, f := newStore(t, s3.Options{})
	boom := errors.New("boom")
	f.hook = func(string, any) error { return boom }
	_, getErr := s.TemporaryURL(t.Context(), "f", time.Minute, drive.URLOptions{})
	_, putErr := s.TemporaryUploadURL(t.Context(), "f", time.Minute, drive.PutOptions{})
	if !errors.Is(getErr, boom) || !errors.Is(putErr, boom) {
		t.Errorf("presign errors = %v, %v", getErr, putErr)
	}

	// A custom client without a presigner cannot sign.
	s, err := s3.NewStore(newFake(), s3.Options{Bucket: "b"})
	if err != nil {
		t.Fatal(err)
	}
	_, getErr = s.TemporaryURL(t.Context(), "f", time.Minute, drive.URLOptions{})
	_, putErr = s.TemporaryUploadURL(t.Context(), "f", time.Minute, drive.PutOptions{})
	if !errors.Is(getErr, drive.ErrUnsupported) || !errors.Is(putErr, drive.ErrUnsupported) {
		t.Errorf("without a presigner = %v, %v", getErr, putErr)
	}
}

// cleanAWSEnv keeps the machine's AWS configuration out of a test.
func cleanAWSEnv(t *testing.T) {
	t.Helper()
	none := filepath.Join(t.TempDir(), "none")
	for k, v := range map[string]string{
		"AWS_CONFIG_FILE": none, "AWS_SHARED_CREDENTIALS_FILE": none, "AWS_PROFILE": "", "AWS_DEFAULT_PROFILE": "",
		"AWS_REGION": "", "AWS_DEFAULT_REGION": "", "AWS_ENDPOINT_URL": "", "AWS_ENDPOINT_URL_S3": "",
		"AWS_ACCESS_KEY_ID": "", "AWS_SECRET_ACCESS_KEY": "", "AWS_SESSION_TOKEN": "",
		"AWS_REQUEST_CHECKSUM_CALCULATION": "", "AWS_EC2_METADATA_DISABLED": "true",
	} {
		t.Setenv(k, v)
	}
}

// presigned opens rawURL with the real SDK client and signs offline.
func presigned(t *testing.T, rawURL string) (get, put *url.URL) {
	t.Helper()
	store, err := s3.Driver.Open(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	signer := store.(drive.Signer)
	g, err := signer.TemporaryURL(t.Context(), "dir/f.txt", time.Minute, drive.URLOptions{DownloadFilename: "x.txt"})
	if err != nil {
		t.Fatal(err)
	}
	p, err := signer.TemporaryUploadURL(t.Context(), "dir/f.txt", time.Minute, drive.PutOptions{ContentType: "text/plain"})
	if err != nil {
		t.Fatal(err)
	}
	if get, err = url.Parse(g); err != nil {
		t.Fatal(err)
	}
	if put, err = url.Parse(p.URL); err != nil {
		t.Fatal(err)
	}
	return get, put
}

func TestOpen(t *testing.T) {
	cleanAWSEnv(t)
	get, put := presigned(t, "s3://AKID:SECRET@bkt/pre?region=eu-west-3&endpoint=http://127.0.0.1:9000&path_style=true&session_token=TOK")
	for _, u := range []*url.URL{get, put} {
		q := u.Query()
		if u.Host != "127.0.0.1:9000" || u.Path != "/bkt/pre/dir/f.txt" || q.Get("X-Amz-Security-Token") != "TOK" ||
			q.Get("X-Amz-Expires") != "60" || !strings.HasPrefix(q.Get("X-Amz-Credential"), "AKID/") ||
			!strings.Contains(q.Get("X-Amz-Credential"), "/eu-west-3/s3/") || strings.Contains(u.String(), "SECRET") {
			t.Errorf("URL = %v", u)
		}
	}
	// A checksum of the empty body in the URL would break every upload.
	for name := range put.Query() {
		if strings.Contains(strings.ToLower(name), "checksum") {
			t.Errorf("upload URL has %s", name)
		}
	}

	get, _ = presigned(t, "s3://AKID:SECRET@bkt?region=us-east-2")
	if get.Host != "bkt.s3.us-east-2.amazonaws.com" || get.Path != "/dir/f.txt" {
		t.Errorf("virtual host URL = %v", get)
	}

	// Without static credentials the SDK's default chain supplies them.
	t.Setenv("AWS_ACCESS_KEY_ID", "ENVKEY")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "ENVSECRET")
	get, _ = presigned(t, "s3://bkt?region=us-east-2&endpoint=https://r2.invalid&path_style=true")
	if get.Host != "r2.invalid" || !strings.HasPrefix(get.Query().Get("X-Amz-Credential"), "ENVKEY/") {
		t.Errorf("default chain URL = %v", get)
	}
	t.Setenv("AWS_REGION", "ap-south-1")
	for _, raw := range []string{"s3://bkt", "s3://AKID:SECRET@bkt"} {
		get, _ = presigned(t, raw)
		if !strings.Contains(get.Query().Get("X-Amz-Credential"), "/ap-south-1/") {
			t.Errorf("AWS_REGION not used: %v", get)
		}
	}
}

func TestOpenErrors(t *testing.T) {
	cleanAWSEnv(t)
	for _, raw := range []string{"s3://bkt", "s3://AKID:SECRET@bkt"} {
		if _, err := s3.Driver.Open(raw); err == nil || !strings.Contains(err.Error(), "region") {
			t.Errorf("Open without a region = %v", err)
		}
	}
	t.Setenv("AWS_PROFILE", "no-such-profile")
	for _, raw := range []string{"s3://bkt?region=x", "s3://AKID:SECRET@bkt"} {
		if _, err := s3.Driver.Open(raw); err == nil || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("Open with a missing profile = %v", err)
		}
	}
}

type appIO struct {
	Path string `json:"path"`
}

type appOut struct {
	Content string             `json:"content"`
	URL     string             `json:"url"`
	Upload  drive.SignedUpload `json:"upload"`
}

func TestApp(t *testing.T) {
	f := newFake()
	store, err := s3.NewStore(f, s3.Options{Bucket: "bkt", PresignClient: f})
	if err != nil {
		t.Fatal(err)
	}
	var cmd *core.Command[appIO, appOut]
	clock := origotest.FreezeTime(time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC))
	origotest.New(t, origo.Options[core.App]{
		Env: origo.NewEnv(nil),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[drive.Config](cfg).Store = store
		},
		Register: func(a *core.App) {
			cmd = a.Command(func(ctx context.Context, in appIO) (out appOut, _ core.NoErrors) {
				err := drive.Put(ctx, in.Path, []byte("content"))
				if err == nil {
					var data []byte
					data, err = drive.Get(ctx, in.Path)
					out.Content = string(data)
				}
				if err == nil {
					out.URL, err = drive.TemporaryURL(ctx, in.Path, time.Hour)
				}
				if err == nil {
					out.Upload, err = drive.TemporaryUploadURL(ctx, in.Path, time.Hour, drive.WithContentType("text/plain"))
				}
				if err != nil {
					t.Error(err)
				}
				return out, nil
			})
		},
	}, origotest.WithClock(clock))
	out, err := cmd.Call(t.Context(), appIO{Path: "a/b.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if out.Content != "content" || !strings.Contains(out.URL, "/a/b.txt?") || out.Upload.Method != http.MethodPut ||
		!out.Upload.ExpiresAt.Equal(clock.Now().Add(time.Hour)) || out.Upload.Headers["Content-Type"] != "text/plain" {
		t.Errorf("out = %+v", out)
	}
}

func appOptions(env map[string]string) origo.Options[core.App] {
	return origo.Options[core.App]{
		Env: origo.NewEnv(env),
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			origo.Section[drive.Config](cfg).Drivers = []drive.Driver{s3.Driver}
		},
		Register: func(*core.App) {},
	}
}

func TestAppDriver(t *testing.T) {
	cleanAWSEnv(t)
	env := map[string]string{
		"DRIVE_DRIVER": "s3",
		"DRIVE_URL":    "s3://AKIDLEAK:SecretLeak@bkt?region=us-east-1&endpoint=http://leak.invalid&session_token=TokLeak",
	}
	app, err := origo.New(appOptions(env))
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Close(context.Background()); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	if handled, code := origo.Builtin(appOptions(env), []string{"about"}, &stdout, &stderr); !handled || code != 0 {
		t.Fatalf("about = %v, %d, %s", handled, code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "s3") {
		t.Errorf("about does not name the driver:\n%s", stdout.String())
	}
	for _, secret := range []string{"AKIDLEAK", "SecretLeak", "TokLeak", "leak.invalid"} {
		if strings.Contains(stdout.String()+stderr.String(), secret) {
			t.Errorf("about shows %q", secret)
		}
	}

	for url, want := range map[string]string{
		"": "requires a URL: s3: invalid URL",
		"s3://AKIDLEAK:SecretLeak@bkt?acl=SecretLeak": "acl must be",
		"http://AKIDLEAK:SecretLeak@bkt":              "s3: invalid URL",
	} {
		env["DRIVE_URL"] = url
		_, err := origo.New(appOptions(env))
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "SecretLeak") || strings.Contains(err.Error(), "AKIDLEAK") {
			t.Errorf("New(%q) = %v, want %q", url, err, want)
		}
	}
}
