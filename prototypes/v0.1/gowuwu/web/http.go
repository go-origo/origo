package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"strings"

	"github.com/gowuwu/gowuwu"
)

const maxBody = 1 << 20

var (
	errTooLarge = gowuwu.Invalid("the body is too large").With(Status(413))
	errBodyKind = gowuwu.Invalid("send JSON or a form").With(Status(415))
	errInternal = &gowuwu.Error{Kind: gowuwu.KindInternal, Detail: "internal error"}
)

var statuses = map[gowuwu.Kind]int{
	gowuwu.KindInvalid:         400,
	gowuwu.KindUnauthenticated: 401,
	gowuwu.KindForbidden:       403,
	gowuwu.KindNotFound:        404,
	gowuwu.KindConflict:        409,
	gowuwu.KindLimited:         429,
	gowuwu.KindUnavailable:     503,
	gowuwu.KindTimeout:         504,
}

func statusOf(e *gowuwu.Error) int {
	if s, ok := e.Find[Status](); ok {
		return int(s)
	}
	if s := statuses[e.Kind]; s != 0 {
		return s
	}
	return 500
}

// Problem is how an error looks on HTTP: application/problem+json (RFC 9457).
type Problem struct {
	Title  string              `json:"title"`
	Status int                 `json:"status"`
	Detail string              `json:"detail"`
	Errors []gowuwu.FieldError `json:"errors,omitempty"`
}

// toProblem uses the names that the client knows, such as a header's.
func (e *endpoint) toProblem(err error) Problem {
	pub, ok := errors.AsType[*gowuwu.Error](err)
	if !ok {
		pub = errInternal
	}
	p := Problem{http.StatusText(statusOf(pub)), statusOf(pub), pub.Detail, nil}
	for _, f := range pub.Fields {
		if e != nil && e.source[f.Field].name != "" {
			f.Field = e.source[f.Field].name
		}
		p.Errors = append(p.Errors, f)
	}
	return p
}

func problem(w http.ResponseWriter, e *endpoint, err error) {
	p := e.toProblem(err)
	b, _ := gowuwu.JSON(p)
	w.Header().Del("X-Content-Type-Options")
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(p.Status)
	_, _ = w.Write(b)
}

func (e *endpoint) handler(cmd *gowuwu.Command) http.Handler {
	if e.raw {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			x := &exchange{w: &reply{ResponseWriter: w}, r: r}
			err := cmd.Run(context.WithValue(r.Context(), exchangeKey{}, x),
				gowuwu.Request{Channel: "http", Meta: r.Header.Get, SetMeta: w.Header().Set},
				func(any) error { return nil })
			if err != nil && x.w.started { // too late for an error, so don't let it look complete
				slog.Error("a rule failed after the handler had answered", "handler", cmd.Name, "error", err)
				x.aborted = true
			}
			if x.aborted {
				panic(http.ErrAbortHandler)
			}
			if err != nil {
				problem(w, e, err)
			}
		})
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		in := input{e: e, w: w, r: r, query: r.URL.Query()}
		stream := streamer{e: e, w: w, r: r}
		req := gowuwu.Request{Channel: "http", Meta: r.Header.Get, SetMeta: w.Header().Set, Read: in.read}
		err := cmd.Run(r.Context(), req, func(out any) error {
			if cmd.Stream {
				return stream.send(out)
			}
			if cmd.Out == nil {
				w.WriteHeader(e.status)
				return nil
			}
			b, err := gowuwu.JSON(out) // before the status, so a failure is still a 500
			if err != nil {
				return fmt.Errorf("encode the output: %w", err)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(e.status)
			_, _ = w.Write(b)
			return nil
		})
		switch {
		case stream.started && err != nil:
			stream.fail(err)
		case err != nil:
			problem(w, e, err)
		case cmd.Stream:
			stream.start() // it may have had no items
		}
	})
}

// input reads the fields of one request.
type input struct {
	e     *endpoint
	w     http.ResponseWriter
	r     *http.Request
	query url.Values
	body  func(gowuwu.Field) (gowuwu.Raw, bool, error)
	err   error
}

func (in *input) read(f gowuwu.Field) (gowuwu.Raw, bool, error) {
	switch p := in.e.source[f.Name]; p.from {
	case "path":
		return gowuwu.Raw{Text: []string{in.r.PathValue(p.name)}}, true, nil
	case "query":
		v := in.query[p.name]
		return gowuwu.Raw{Text: v}, v != nil, nil
	case "header":
		v := in.r.Header.Values(p.name)
		return gowuwu.Raw{Text: v}, v != nil, nil
	case "cookie":
		ck, err := in.r.Cookie(p.name)
		if err != nil {
			return gowuwu.Raw{}, false, nil
		}
		return gowuwu.Raw{Text: []string{ck.Value}}, true, nil
	}
	if in.body == nil && in.err == nil {
		in.body, in.err = readBody(in.w, in.r, in.e.body)
	}
	if in.err != nil {
		return gowuwu.Raw{}, false, in.err
	}
	return in.body(f)
}

// readBody reads JSON or an HTML form.
func readBody(w http.ResponseWriter, r *http.Request, fields []gowuwu.Field) (func(gowuwu.Field) (gowuwu.Raw, bool, error), error) {
	kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			return nil, errTooLarge
		}
		return nil, gowuwu.Invalid("the body can't be read")
	}
	switch {
	case kind == "application/x-www-form-urlencoded":
		form, err := url.ParseQuery(string(data))
		if err != nil {
			return nil, gowuwu.Invalid("the form is not valid")
		}
		return func(f gowuwu.Field) (gowuwu.Raw, bool, error) {
			return gowuwu.Raw{Text: form[f.Name]}, form[f.Name] != nil && f.Textual(), nil
		}, nil
	case kind == "application/json", kind == "" && r.Header.Get("Content-Type") == "", strings.HasSuffix(kind, "+json"):
		return gowuwu.ReadJSON(data, fields), nil
	}
	return nil, errBodyKind
}

// streamer sends one JSON value per line, or server-sent events if the client asks for them.
// The status is sent with the first item, so an earlier error is a normal error response.
type streamer struct {
	e       *endpoint
	w       http.ResponseWriter
	r       *http.Request
	started bool
}

func (s *streamer) sse() bool { return strings.Contains(s.r.Header.Get("Accept"), "text/event-stream") }

func (s *streamer) start() {
	if s.started {
		return
	}
	s.started = true
	s.w.Header().Set("Content-Type", "application/x-ndjson")
	if s.sse() {
		s.w.Header().Set("Content-Type", "text/event-stream")
	}
	s.w.WriteHeader(s.e.status)
}

func (s *streamer) send(item any) error {
	b, err := gowuwu.JSON(item)
	if err != nil {
		return err
	}
	s.start()
	format := "%s\n"
	if s.sse() {
		format = "data: %s\n\n"
	}
	if _, err = fmt.Fprintf(s.w, format, b); err != nil {
		return err
	}
	return http.NewResponseController(s.w).Flush()
}

func (s *streamer) fail(err error) {
	if !s.sse() {
		panic(http.ErrAbortHandler) // a cut connection can't be mistaken for the end
	}
	b, _ := gowuwu.JSON(s.e.toProblem(err))
	_, _ = fmt.Fprintf(s.w, "event: error\ndata: %s\n\n", b)
}
