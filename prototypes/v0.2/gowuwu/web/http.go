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
	"github.com/gowuwu/gowuwu/internal/channel"
)

const maxBody = 1 << 20

var (
	errTooLarge = &gowuwu.Error{Status: 413, Code: "body_too_large", Message: "the body is too large"}
	errBodyKind = &gowuwu.Error{Status: 415, Code: "unsupported_body", Message: "send JSON or a form"}
	errBadInput = &gowuwu.Error{Status: 400, Code: "invalid_input", Message: "the input is not valid"}
	errInternal = &gowuwu.Error{Status: 500, Code: "internal", Message: "internal error"}
)

// Problem is how an error looks on HTTP: application/problem+json (RFC 9457).
type Problem struct {
	Title  string              `json:"title"`
	Status int                 `json:"status"`
	Code   string              `json:"code"`
	Detail string              `json:"detail"`
	Errors []gowuwu.FieldError `json:"errors,omitempty"`
}

// toProblem uses the names that the client knows, such as a header's.
func (e *endpoint) toProblem(err error) Problem {
	pub, ok := errors.AsType[*gowuwu.Error](err)
	if !ok {
		pub = errInternal
	}
	p := Problem{http.StatusText(pub.Status), pub.Status, pub.Code, pub.Message, nil}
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
	if pub, ok := errors.AsType[*gowuwu.Error](err); ok && pub.Data != nil {
		if body := pub.Body(); body != nil {
			if data, err := gowuwu.JSON(body); err == nil && len(data) > 2 {
				b = append(append(data[:len(data)-1], ','), b[1:]...)
			}
		}
		errorHeaders(w, pub.Data)
	}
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
				channel.HTTP, channel.Request{Outside: outside(r)}, nil)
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
		req := channel.Request{Read: in.read, Outside: outside(r)}
		status := e.status
		req.Details = func(out any) (err error) { status, err = e.details(w, out); return err }
		err := cmd.Run(r.Context(), channel.HTTP, req, func(out any) error {
			if cmd.Stream {
				return stream.send(out)
			}
			if cmd.Out == nil {
				w.WriteHeader(status)
				return nil
			}
			if raw, ok := out.([]byte); ok && w.Header().Get("Content-Type") != "" {
				w.WriteHeader(status)
				_, _ = w.Write(raw)
				return nil
			}
			b, err := gowuwu.JSON(out) // before the status, so a failure is still a 500
			if err != nil {
				return fmt.Errorf("encode the output: %w", err)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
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

// outside is what rules read from a request.
func outside(r *http.Request) func(kind, name string) string {
	return func(kind, name string) string {
		if kind == "header" {
			return r.Header.Get(name)
		}
		if c, err := r.Cookie(name); err == nil {
			return c.Value
		}
		return ""
	}
}

// input reads the fields of one request.
type input struct {
	e     *endpoint
	w     http.ResponseWriter
	r     *http.Request
	query url.Values
	body  func(field string) (channel.Raw, bool, error)
	err   error
}

func (in *input) read(field string) (channel.Raw, bool, error) {
	switch p := in.e.source[field]; p.from {
	case "path":
		return channel.Raw{Text: []string{in.r.PathValue(p.name)}}, true, nil
	case "query":
		v := in.query[p.name]
		return channel.Raw{Text: v}, v != nil, nil
	case "header":
		v := in.r.Header.Values(p.name)
		return channel.Raw{Text: v}, v != nil, nil
	case "cookie":
		ck, err := in.r.Cookie(p.name)
		if err != nil {
			return channel.Raw{}, false, nil
		}
		return channel.Raw{Text: []string{ck.Value}}, true, nil
	}
	if in.body == nil && in.err == nil {
		in.body, in.err = readBody(in.w, in.r, in.e.body)
	}
	if in.err != nil {
		return channel.Raw{}, false, in.err
	}
	return in.body(field)
}

// readBody reads JSON or an HTML form.
func readBody(w http.ResponseWriter, r *http.Request, fields []gowuwu.Field) (func(field string) (channel.Raw, bool, error), error) {
	kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			return nil, errTooLarge
		}
		return nil, &gowuwu.Error{Status: 400, Code: "invalid_input", Message: "the body can't be read"}
	}
	switch {
	case kind == "application/x-www-form-urlencoded":
		form, err := url.ParseQuery(string(data))
		if err != nil {
			return nil, &gowuwu.Error{Status: 400, Code: "invalid_input", Message: "the form is not valid"}
		}
		text := map[string][]string{}
		for _, f := range fields {
			if f.Textual() {
				text[f.Name] = form[f.Name]
			}
		}
		return func(field string) (channel.Raw, bool, error) {
			return channel.Raw{Text: text[field]}, text[field] != nil, nil
		}, nil
	case kind == "application/json", kind == "" && r.Header.Get("Content-Type") == "", strings.HasSuffix(kind, "+json"):
		return gowuwu.ReadJSON(channel.HTTP, data, fields), nil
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
