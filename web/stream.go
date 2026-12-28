package web

import (
	"bytes"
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
	flushEvent := func() error {
		buf.WriteString("\n\n")
		if _, err := w.Write(buf.Bytes()); err != nil {
			return err
		}
		return rc.Flush()
	}
	// RunStream never calls send after it returns, and Stream serializes the calls.
	err := e.cmd.RunStream(channel.Key{}, r.Context(), "http", req, func(item any) error { //nolint:contextcheck // send has no ctx parameter: it logs with the request context
		buf.Reset()
		buf.WriteString("event: item\ndata: ")
		if err := channel.WriteResultJSON(&buf, item, e.out.NoDuration); err != nil {
			e.cmd.ReportFailure(channel.Key{}, r.Context(), "http", "a stream item can't be JSON", err)
			return core.Internal
		}
		if !committed {
			if err := commit(); err != nil {
				return err
			}
		}
		return flushEvent()
	})
	if err != nil && !committed {
		e.writeErrorWithHeaders(r.Context(), w, err, sink.snapshot())
		return
	}
	if !committed && commit() != nil {
		return
	}
	buf.Reset()
	if err != nil {
		problem := getBuffer()
		defer putBuffer(problem)
		_, _ = e.problem(r.Context(), problem, err)
		buf.WriteString("event: error\ndata: ")
		buf.Write(bytes.TrimRight(problem.Bytes(), "\n"))
	} else {
		buf.WriteString("event: done\ndata: null")
	}
	_ = flushEvent()
}
