package web

import (
	"bytes"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

var (
	contentTypeEventStream = []string{"text/event-stream"}[:1:1]
	noCacheHeader          = []string{"no-cache"}[:1:1]
)

// serveStream answers a stream command with Server-Sent Events. Headers wait for the
// first item, so a failure before it is still a plain problem+json with its status.
func (e *endpoint) serveStream(w http.ResponseWriter, r *http.Request, req channel.Request) {
	// Not pooled: a goroutine of the command may still call SetResponseHeader.
	sink := &headerSink{}
	defer sink.close()
	req.ResponseHeaderSink = sink
	rc := http.NewResponseController(w)
	committed := false
	commit := func() error {
		committed = true
		applyResponseHeaders(w, sink.snapshot())
		sink.close() // the headers are on the wire: later SetResponseHeader calls are dropped
		if e.writeTimeout == 0 {
			_ = rc.SetWriteDeadline(time.Time{}) // the server's WriteTimeout would cut the stream
		}
		h := w.Header()
		h.Del("Content-Length")
		h["Content-Type"] = contentTypeEventStream
		h["Cache-Control"] = noCacheHeader
		h["X-Content-Type-Options"] = nosniffHeader
		w.WriteHeader(http.StatusOK)
		return rc.Flush()
	}
	var buf bytes.Buffer
	event := func(name string, data []byte) error {
		buf.Reset()
		buf.WriteString("event: ")
		buf.WriteString(name)
		buf.WriteString("\ndata: ")
		buf.Write(data)
		buf.WriteString("\n\n")
		if _, err := w.Write(buf.Bytes()); err != nil {
			return err
		}
		return rc.Flush()
	}
	// RunStream never calls send after it returns, and Stream serializes the calls.
	err := e.cmd.RunStream(channel.Key{}, r.Context(), "http", req, func(item any) error { //nolint:contextcheck // send has no ctx parameter: it logs with the request context
		data, err := channel.MarshalJSON(e.out.Of(item))
		if err != nil {
			slog.ErrorContext(r.Context(), "a stream item can't be JSON", "command", e.cmd.String(), "error", err)
			return core.Internal
		}
		if !committed {
			if err := commit(); err != nil {
				return err
			}
		}
		return event("item", data)
	})
	if err != nil && !committed {
		e.writeErrorWithHeaders(w, err, sink.snapshot())
		return
	}
	if !committed && commit() != nil {
		return
	}
	if err != nil {
		problem := getBuffer()
		defer putBuffer(problem)
		_, _ = e.problem(problem, err)
		_ = event("error", bytes.TrimRight(problem.Bytes(), "\n"))
		return
	}
	_ = event("done", []byte("null"))
}
