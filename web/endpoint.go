package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

type endpoint struct {
	cmd                   *core.Info
	view                  core.View
	out                   *core.Output
	raw                   http.Handler
	method, path, pattern string
	params                []param
	source                map[string]param
	pathNames             []string // the wildcards of path, in order: the trie's captures
	body                  []core.Field
	bodySet               *core.FieldSet
	maxBody               int64
	rawMaxBody            int64         // 0: the raw Handler reads the body unlimited
	readTimeout           time.Duration // 0: the server's; NoTimeout: none
	writeTimeout          time.Duration // 0: the server's; NoTimeout: none
	undocumented          bool
	status                int
	errStatus             map[string]int
	contentType           bool
	needsReq              bool
	singleErrCode         string
	singleErrStatus       int

	hasPath, hasQuery, hasBody, hasOutside bool
}

type param struct {
	core.Field
	from, name string
	pathIdx    int
}

func newEndpoint(cmd *core.Info, maxBody int64) (*endpoint, error) {
	view, ok := cmd.For("http")
	if !ok {
		return nil, errors.New("the command has no HTTP view")
	}
	set, err := readSettings(cmd)
	if err != nil {
		return nil, err
	}
	ownLimit := set.maxBody > 0
	if ownLimit {
		maxBody = set.maxBody
	}
	method, path := cmd.Method("http"), cmd.Address("http")
	e := &endpoint{
		cmd: cmd, view: view, out: cmd.Output(), raw: cmd.RawHTTPHandler(channel.Key{}), maxBody: maxBody,
		method: method, path: path, pattern: routePattern(method, path),
	}
	if ownLimit && e.raw != nil {
		e.rawMaxBody = maxBody
	}
	e.readTimeout, e.writeTimeout, e.undocumented = set.readTimeout, set.writeTimeout, set.undocumented
	pathPos := map[string]int{}
	for seg := range strings.SplitSeq(e.path, "/") {
		if name, _, ok := channel.PathParam(seg); ok {
			pathPos[name] = len(pathPos)
			e.pathNames = append(e.pathNames, name)
		}
	}
	var errs []error
	seen := map[[2]string]string{}
	for _, f := range view.Fields {
		if !f.Normal("http") {
			continue
		}
		from, name, _ := channel.Tag(f.Tag, "http")
		if name == "" {
			name = f.Name
		}
		idx, inPath := pathPos[name]
		switch {
		case from == "" && inPath:
			from = "path"
		case from == "" && slices.Contains([]string{"GET", "DELETE", "HEAD", "OPTIONS"}, e.method):
			from = "query"
		case from == "":
			from = "body"
		}
		switch from {
		case "body":
			e.body = append(e.body, f)
		case "path", "query":
			if from == "path" && !inPath {
				errs = append(errs, fmt.Errorf("%q comes from the path, but %s has no {%s}", f.Name, e.path, name))
				continue
			}
			if prev, dup := seen[[2]string{from, name}]; dup {
				errs = append(errs, fmt.Errorf("%q and %q both read the %s parameter %q", prev, f.Name, from, name))
				continue
			}
			seen[[2]string{from, name}] = f.Name
			if from == "query" {
				idx = -1
			}
			p := param{f, from, name, idx}
			e.params = append(e.params, p)
			e.hasPath = e.hasPath || from == "path"
			e.hasQuery = e.hasQuery || from == "query"
		}
	}
	if len(e.params) > 8 {
		e.source = make(map[string]param, len(e.params))
		for _, p := range e.params {
			e.source[p.Name] = p
		}
	}
	e.hasBody = len(e.body) > 0
	if e.raw != nil {
		for _, f := range e.body { // the handler must get the body unread
			errs = append(errs, fmt.Errorf(`raw Handler %s: middleware/resolver field %q would consume the request body; tag it http:"query" or http:"header"`, e.path, f.Name))
		}
	}
	if e.hasBody {
		e.bodySet = core.NewFieldSet(e.body)
	}
	e.hasOutside = slices.ContainsFunc(view.Outside, func(o core.Outside) bool { return o.Channel == "http" })
	e.needsReq = e.hasPath || e.hasQuery || e.hasBody || e.hasOutside
	switch len(view.Errors) {
	case 0:
	case 1:
		x := view.Errors[0]
		e.singleErrCode, e.singleErrStatus = x.Code, statusOf(x)
	default:
		e.errStatus = make(map[string]int, len(view.Errors))
		for _, x := range view.Errors {
			e.errStatus[x.Code] = statusOf(x)
		}
		if len(e.errStatus) == 1 {
			for code, status := range e.errStatus {
				e.singleErrCode, e.singleErrStatus = code, status
			}
			e.errStatus = nil
		}
	}
	if e.raw == nil {
		e.contentType = slices.ContainsFunc(e.out.Headers, isContentType)
		switch {
		case e.out.Statuses != nil:
			e.status = e.out.Statuses[0]
		case e.out.Result == nil:
			e.status = http.StatusNoContent
		default:
			e.status = http.StatusOK
		}
	}
	return e, errors.Join(errs...)
}

func (e *endpoint) findParam(field string) (param, bool) {
	if len(e.params) > 8 {
		p, ok := e.source[field]
		return p, ok
	}
	for _, p := range e.params {
		if p.Name == field {
			return p, true
		}
	}
	return param{}, false
}

func (e *endpoint) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if e.raw == nil {
		e.serveMatched(w, r, nil)
		return
	}
	e.applyDeadlines(w)
	r.Pattern = e.pattern
	q := getRequest(e, w, r)
	defer putRequest(q)
	// Do not pool headerSink so lingering goroutines cannot affect later requests.
	sink := &headerSink{}
	defer sink.close()
	req := q.channelRequestNoSink()
	req.ResponseHeaderSink = sink
	ran, applied := false, 0
	rw := &rawWriter{ResponseWriter: w}
	err := e.cmd.RunRaw(channel.Key{}, r.Context(), "http", req, func(ctx context.Context) {
		hdrs := sink.snapshot()
		applyResponseHeaders(w, hdrs)
		ran, applied = true, len(hdrs)
		rr := r.WithContext(ctx)
		// net/http removes the temporary files of MultipartForm only from the request it made.
		defer func() { r.MultipartForm = rr.MultipartForm }()
		if e.rawMaxBody > 0 && rr.Body != nil {
			rr.Body = http.MaxBytesReader(channel.ServerWriter(w), rr.Body, e.rawMaxBody)
		}
		e.raw.ServeHTTP(rw.wrap(), rr)
	})
	if err == nil || rw.wrote || rw.hijacked {
		return // once the handler has answered, the status can't change
	}
	if ran {
		w.Header().Del("Content-Length") // the handler's, for a body it never wrote
	}
	e.writeErrorWithHeaders(r.Context(), w, err, sink.snapshot()[applied:])
}

// serveMatched runs a typed endpoint with captures from the trie, if present.
func (e *endpoint) serveMatched(w http.ResponseWriter, r *http.Request, fastParams []string) {
	e.applyDeadlines(w)
	r.Pattern = e.pattern
	// As ServeMux would, so that middleware sees the same request on both paths.
	for i, v := range fastParams {
		r.SetPathValue(e.pathNames[i], v)
	}
	req := channel.Request{RemoteAddr: r.RemoteAddr}
	if e.needsReq {
		q := getRequest(e, w, r)
		defer putRequest(q)
		q.paramCount = copy(q.paramVals[:], fastParams)
		q.hasFastParams = q.paramCount > 0
		req = q.channelRequestNoSink()
	}
	if e.cmd.Stream {
		e.serveStream(w, r, req)
		return
	}
	out, hdrs, err := e.cmd.RunWithHeaders(channel.Key{}, r.Context(), "http", req)
	if err == nil {
		err = e.reply(r.Context(), w, out, hdrs)
	}
	if err != nil {
		e.writeErrorWithHeaders(r.Context(), w, err, hdrs)
	}
}
