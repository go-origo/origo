package httpclienttest

import (
	"errors"
	"fmt"
	"net/http"
	"sync"

	"github.com/go-origo/origo/httpclient"
	"github.com/go-origo/origo/internal/channel"
)

// Answer is what a [Fake] answers a request with: a [Response] of [JSON] or [Status],
// [FailedConnection], a [Sequence], or an [AnswerFunc].
type Answer interface {
	answer(req *Request) (Response, error)
}

// Response is an answer with a status, headers and a body. Its methods return a copy.
type Response struct {
	status int
	header http.Header
	body   []byte
}

// Status returns an answer with status and an empty body.
func Status(status int) Response { return Response{status: status, header: http.Header{}} }

// JSON returns an answer with status and v as JSON. It panics when v does not encode.
func JSON(status int, v any) Response {
	body, err := channel.MarshalJSON(v)
	if err != nil {
		panic(fmt.Sprintf("httpclienttest: the JSON of the answer can't be encoded: %v", err))
	}
	return Status(status).WithHeader("Content-Type", "application/json").WithBody(body)
}

// WithHeader returns r with the header name set to value.
func (r Response) WithHeader(name, value string) Response {
	r.header = r.header.Clone()
	if r.header == nil {
		r.header = http.Header{}
	}
	r.header.Set(name, value)
	return r
}

// WithBody returns r with body.
func (r Response) WithBody(body []byte) Response {
	r.body = body
	return r
}

func (r Response) answer(*Request) (Response, error) { return r, nil }

type failedConnection struct{}

// FailedConnection returns an answer for a host that cannot be reached: the request fails with a
// [*httpclient.ConnectionError].
func FailedConnection() Answer { return failedConnection{} }

func (failedConnection) answer(*Request) (Response, error) {
	return Response{}, errors.New("the connection failed (faked)")
}

// AnswerFunc is an answer that depends on the request.
type AnswerFunc func(req *Request) Answer

func (f AnswerFunc) answer(req *Request) (Response, error) { return f(req).answer(req) }

// Sequence gives each request the next of its answers. It is safe for concurrent use.
type Sequence struct {
	mu      sync.Mutex
	answers []Answer
	empty   Answer
}

// NewSequence returns a sequence of answers, such as an API that fails twice:
//
//	httpclienttest.NewSequence(
//		httpclienttest.FailedConnection(),
//		httpclienttest.Status(503),
//		httpclienttest.JSON(200, repo),
//	)
//
// Requests after the last answer fail with [httpclient.ErrNotFaked], unless
// [Sequence.WhenEmpty] says how to answer them.
func NewSequence(answers ...Answer) *Sequence {
	return &Sequence{answers: answers}
}

// WhenEmpty sets the answer for each request after the last one, and returns s.
func (s *Sequence) WhenEmpty(answer Answer) *Sequence {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.empty = answer
	return s
}

func (s *Sequence) next() Answer {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.answers) == 0 {
		return s.empty
	}
	next := s.answers[0]
	s.answers = s.answers[1:]
	return next
}

func (s *Sequence) answer(req *Request) (Response, error) {
	next := s.next()
	if next == nil {
		return Response{}, fmt.Errorf("%w: the sequence has no answers left", httpclient.ErrNotFaked)
	}
	return next.answer(req)
}
