package httpclient

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"mime/multipart"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
)

// payload is the body of a request: bytes, or the fields of a form.
type payload struct {
	bytes       []byte
	contentType string
	form        url.Values
}

// Attachment is a file for [Client.Attach], from [AttachData] or [AttachFile].
type Attachment struct {
	name        string
	contentType string
	open        func() (io.ReadCloser, error)
}

// AttachData returns an attachment of data, which it does not copy, with the file name name.
func AttachData(data []byte, name string) Attachment {
	return Attachment{name: name, open: func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(data)), nil
	}}
}

// AttachFile returns an attachment of the file at path, which is read while the request is
// sent and not held in memory. Its name is the last element of path.
func AttachFile(path string) Attachment {
	return Attachment{name: filepath.Base(path), open: func() (io.ReadCloser, error) {
		return os.Open(path) //nolint:gosec // G304: the app chooses the file it sends
	}}
}

// As returns a copy of a with another file name.
func (a Attachment) As(name string) Attachment {
	a.name = name
	return a
}

// WithMime returns a copy of a with contentType in place of the type that the extension of its
// file name has.
func (a Attachment) WithMime(contentType string) Attachment {
	a.contentType = contentType
	return a
}

// ContentType returns the content type a is sent with, application/octet-stream when neither
// [Attachment.WithMime] nor the file name says it.
func (a Attachment) ContentType() string {
	if a.contentType != "" {
		return a.contentType
	}
	if guessed, _, err := mime.ParseMediaType(mime.TypeByExtension(filepath.Ext(a.name))); err == nil {
		return guessed
	}
	return "application/octet-stream"
}

type attachment struct {
	field string
	Attachment
}

// outgoing is the body of a request, which open reads from its start for each attempt and
// redirect.
type outgoing struct {
	open        func() (io.ReadCloser, error)
	length      int64
	contentType string
}

// body returns the body to send, nil for none.
func (s *settings) body() (*outgoing, error) {
	switch p := s.payload; {
	case len(s.attachments) > 0:
		return s.multipart()
	case p.form != nil:
		return bytesBody([]byte(p.form.Encode()), "application/x-www-form-urlencoded"), nil
	case p.bytes != nil:
		return bytesBody(p.bytes, p.contentType), nil
	}
	return nil, nil
}

func bytesBody(body []byte, contentType string) *outgoing {
	return &outgoing{
		open:        func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil },
		length:      int64(len(body)),
		contentType: contentType,
	}
}

// multipart returns a form of the fields and attachments, which streams the files.
func (s *settings) multipart() (*outgoing, error) {
	if s.payload.bytes != nil {
		return nil, errors.New("httpclient: files can't be attached to the body of JSON or Body: send the other fields with Form")
	}
	for _, file := range s.attachments {
		if file.open == nil {
			return nil, fmt.Errorf("httpclient: the %s attachment is empty: make it with AttachData or AttachFile", file.field)
		}
		// A line break would let the name or type add headers to its part.
		if strings.ContainsFunc(file.name, unicode.IsControl) || !validHeaderValue(file.contentType) {
			return nil, fmt.Errorf("httpclient: the file name or type of the %s attachment contains control characters", file.field)
		}
	}
	boundary := multipart.NewWriter(io.Discard).Boundary()
	open := func() (io.ReadCloser, error) {
		// Opened before the request, so that a missing file is not a failed connection.
		files := make([]io.ReadCloser, 0, len(s.attachments))
		closeAll := func() {
			for _, f := range files {
				_ = f.Close()
			}
		}
		for _, file := range s.attachments {
			f, err := file.open()
			if err != nil {
				closeAll()
				return nil, fmt.Errorf("httpclient: the %s attachment can't be read: %w", file.field, err)
			}
			files = append(files, f)
		}
		r, w := io.Pipe()
		go func() {
			defer closeAll()
			_ = w.CloseWithError(s.writeMultipart(w, boundary, files))
		}()
		return r, nil
	}
	return &outgoing{open: open, length: -1, contentType: "multipart/form-data; boundary=" + boundary}, nil
}

func (s *settings) writeMultipart(w io.Writer, boundary string, files []io.ReadCloser) error {
	form := multipart.NewWriter(w)
	if err := form.SetBoundary(boundary); err != nil {
		return err
	}
	for _, key := range slices.Sorted(maps.Keys(s.payload.form)) {
		for _, value := range s.payload.form[key] {
			if err := form.WriteField(key, value); err != nil {
				return err
			}
		}
	}
	for i, file := range s.attachments {
		part, err := form.CreatePart(textproto.MIMEHeader{
			"Content-Disposition": {multipart.FileContentDisposition(file.field, file.name)},
			"Content-Type":        {file.ContentType()},
		})
		if err != nil {
			return err
		}
		if _, err := io.Copy(part, files[i]); err != nil {
			return err
		}
	}
	return form.Close()
}
