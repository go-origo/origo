// Package providertest serves recorded streams to the drivers of origo/ai.
package providertest

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-origo/origo/ai"
	"github.com/go-origo/origo/core"
)

// Server answers each request with the next of its streams and keeps the requests.
type Server struct {
	*httptest.Server
	Paths   []string
	Headers []http.Header
	Bodies  []map[string]any
}

// Serve starts a Server. A stream is the data of its events.
func Serve(t testing.TB, streams ...[]string) *Server {
	s := &Server{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.UnmarshalRead(r.Body, &body); err != nil {
			t.Errorf("request: %v", err)
		}
		n := len(s.Bodies)
		s.Paths, s.Headers, s.Bodies = append(s.Paths, r.URL.Path), append(s.Headers, r.Header), append(s.Bodies, body)
		if n >= len(streams) {
			t.Errorf("request %d has no stream", n+1)
			return
		}
		_, _ = w.Write([]byte("data: " + strings.Join(streams[n], "\n\ndata: ") + "\n\n"))
	}))
	t.Cleanup(s.Close)
	return s
}

// JSON returns the JSON of v, to compare a part of a request.
func JSON(t testing.TB, v any) string {
	t.Helper()
	data, err := json.Marshal(v, json.Deterministic(true))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// Generate opens d on url and returns the text it streamed and its step.
func Generate(ctx context.Context, d ai.Driver, url string, req ai.Request) (text string, step *ai.Step, err error) {
	p, err := d.Open(url)
	if err != nil {
		return "", nil, err
	}
	for c, err := range p.Generate(ctx, req) {
		if err != nil {
			return text, nil, err
		}
		text += c.Text
		if c.Done != nil {
			step = c.Done
			step.Message.Role = ai.RoleAssistant // as a run does
		}
	}
	return text, step, nil
}

// Request asks model for something, with a tool and an output.
func Request(model string, messages ...ai.Message) ai.Request {
	schema := &core.Schema{Type: "object", Properties: map[string]*core.Schema{"id": {Type: "integer"}}, Required: []string{"id"}}
	return ai.Request{
		Model: model, Instructions: "Help.", Messages: messages, Output: schema,
		Tools: []ai.ToolSpec{{Name: "lookup", Description: "Find.", Schema: schema}},
	}
}
