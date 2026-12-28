package web

import (
	"bytes"
	"errors"
	"io"
	"math"
	"mime"
	"net/http"
	"strings"
	"sync"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

type limitedBodyReader struct {
	r        io.Reader
	rem      int64
	overflow bool
}

func (l *limitedBodyReader) Read(p []byte) (int, error) {
	if l.overflow {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	if int64(len(p))-1 > l.rem {
		p = p[:l.rem+1]
	}
	n, err := l.r.Read(p)
	if int64(n) > l.rem {
		l.rem = 0
		l.overflow = true
		return 0, io.EOF
	}
	l.rem -= int64(n)
	return n, err
}

type request struct {
	e             *endpoint
	w             http.ResponseWriter
	r             *http.Request
	query         map[string][]string
	rawQuery      string
	hasQuery      bool
	body          func(string) (channel.Raw, bool, error)
	bodyBuf       *bytes.Buffer
	rawBody       []byte
	rawBodyRead   bool
	bodyErr       error
	bodyRead      bool
	limitReader   limitedBodyReader
	paramVals     [maxFastParams]string
	paramCount    int
	hasFastParams bool

	readFn     func(string) (channel.Raw, bool, error)
	readBodyFn func() ([]byte, error)
	outsideFn  func(string, string) ([]string, bool)
}

var requestPool = sync.Pool{
	New: func() any {
		q := &request{}
		q.readFn = q.read
		q.readBodyFn = q.readRawBody
		q.outsideFn = q.outside
		return q
	},
}

func getRequest(e *endpoint, w http.ResponseWriter, r *http.Request) *request {
	q := requestPool.Get().(*request)
	q.e = e
	q.w = w
	q.r = r
	return q
}

func putRequest(q *request) {
	if q.bodyBuf != nil {
		putBuffer(q.bodyBuf)
		q.bodyBuf = nil
	}
	q.e = nil
	q.w = nil
	q.r = nil
	q.query = nil
	q.rawQuery = ""
	q.hasQuery = false
	q.body = nil
	q.rawBody = nil
	q.rawBodyRead = false
	q.bodyErr = nil
	q.bodyRead = false
	q.limitReader = limitedBodyReader{}
	clear(q.paramVals[:q.paramCount])
	q.paramCount = 0
	q.hasFastParams = false
	requestPool.Put(q)
}

func (q *request) channelRequestNoSink() channel.Request {
	req := channel.Request{RemoteAddr: q.r.RemoteAddr}
	if q.e.hasPath || q.e.hasQuery || q.e.hasBody {
		req.Read = q.readFn
	}
	if q.e.hasBody && !q.e.hasPath && !q.e.hasQuery {
		req.ReadBody = q.readBodyFn
	}
	if q.e.hasOutside {
		req.Outside = q.outsideFn
	}
	return req
}

func (q *request) outside(kind, name string) ([]string, bool) {
	switch kind {
	case "header":
		v := q.r.Header.Values(name)
		return v, len(v) > 0
	case "cookie":
		cookies := q.r.CookiesNamed(name)
		values := make([]string, len(cookies))
		for i, c := range cookies {
			values[i] = c.Value
		}
		return values, len(values) > 0
	}
	return nil, false
}

func scanSingleQuery(rawQuery, name string) (val string, found bool, ok bool) {
	n := len(rawQuery)
	if n == 0 {
		return "", false, true
	}
	count := 0
	for i := 0; i < n; {
		count++
		if count > 1000 {
			return "", false, false
		}
		start := i
		eq := -1
		valEsc := false
		for i < n {
			c := rawQuery[i]
			if c == '&' {
				break
			}
			switch c {
			case ';':
				return "", false, false
			case '=':
				if eq < 0 {
					eq = i
				}
			case '%', '+':
				if eq < 0 {
					return "", false, false
				}
				valEsc = true
			}
			i++
		}
		end := i
		if i < n {
			i++
		}
		if start == end {
			continue
		}
		var k, v string
		if eq >= 0 {
			k, v = rawQuery[start:eq], rawQuery[eq+1:end]
		} else {
			k = rawQuery[start:end]
		}
		if k == name {
			if found || valEsc {
				return "", false, false
			}
			val = v
			found = true
		}
	}
	return val, found, true
}

func (q *request) read(field string) (channel.Raw, bool, error) {
	if p, ok := q.e.findParam(field); ok {
		if p.from == "path" {
			if q.hasFastParams && p.pathIdx >= 0 && p.pathIdx < q.paramCount {
				return channel.Raw{Single: q.paramVals[p.pathIdx], HasSingle: true}, true, nil
			}
			return channel.Raw{Single: q.r.PathValue(p.name), HasSingle: true}, true, nil
		}
		if q.query == nil {
			if !q.hasQuery {
				if q.r.URL != nil {
					q.rawQuery = q.r.URL.RawQuery
				}
				q.hasQuery = true
			}
			if val, found, ok := scanSingleQuery(q.rawQuery, p.name); ok {
				if !found {
					return channel.Raw{}, false, nil
				}
				return channel.Raw{Single: val, HasSingle: true}, true, nil
			}
			q.query = q.r.URL.Query()
		}
		v, ok := q.query[p.name]
		return channel.Raw{Text: v}, ok, nil
	}
	if !q.bodyRead { // only now, so a 401 doesn't need it
		q.body, q.bodyErr = q.readBody()
		q.bodyRead = true
	}
	if q.bodyErr != nil {
		return channel.Raw{}, false, q.bodyErr
	}
	return q.body(field)
}

func (q *request) readRawBody() ([]byte, error) {
	if !q.rawBodyRead {
		q.rawBodyRead = true
		q.rawBody, q.bodyErr = q.loadBody()
	}
	return q.rawBody, q.bodyErr
}

const maxPooledBuffer = 256 << 10

func (q *request) loadBody() ([]byte, error) {
	// A missing type is refused too: browsers send cross-site bodies without one, no preflight.
	var ct string
	if v := q.r.Header["Content-Type"]; len(v) > 0 {
		ct = v[0]
	}
	if ct != "application/json" {
		if kind, _, _ := mime.ParseMediaType(ct); kind != "application/json" && !strings.HasSuffix(kind, "+json") {
			return nil, &httpError{http.StatusUnsupportedMediaType, "unsupported_body", "send JSON"}
		}
	}
	cl := q.r.ContentLength
	if cl > q.e.maxBody {
		var one [1]byte
		_, _ = http.MaxBytesReader(channel.ServerWriter(q.w), q.r.Body, 0).Read(one[:])
		return nil, &httpError{http.StatusRequestEntityTooLarge, "body_too_large", "the body is too large"}
	}
	var buf *bytes.Buffer
	if cl > maxPooledBuffer && cl <= int64(math.MaxInt-bytes.MinRead) {
		buf = bytes.NewBuffer(make([]byte, 0, int(cl)+bytes.MinRead))
	} else {
		buf = getBuffer()
		q.bodyBuf = buf
		if cl > 0 && cl <= maxPooledBuffer {
			if want := min(int(cl)+bytes.MinRead, maxPooledBuffer); buf.Cap() < want {
				buf.Grow(want)
			}
		}
	}
	q.limitReader = limitedBodyReader{r: q.r.Body, rem: q.e.maxBody}
	_, err := buf.ReadFrom(&q.limitReader)
	if q.limitReader.overflow {
		var one [1]byte
		_, _ = http.MaxBytesReader(channel.ServerWriter(q.w), q.r.Body, 0).Read(one[:])
		return nil, &httpError{http.StatusRequestEntityTooLarge, "body_too_large", "the body is too large"}
	}
	if err != nil {
		if _, large := errors.AsType[*http.MaxBytesError](err); large {
			return nil, &httpError{http.StatusRequestEntityTooLarge, "body_too_large", "the body is too large"}
		}
		return nil, &httpError{http.StatusBadRequest, "invalid_body", "the body can't be read"}
	}
	return buf.Bytes(), nil
}

func (q *request) readBody() (func(string) (channel.Raw, bool, error), error) {
	data, err := q.readRawBody()
	if err != nil {
		return nil, err
	}
	return core.ReadJSONSet(channel.Key{}, data, q.e.bodySet)
}
