package trpc

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"mime"
	"net/http"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gowuwu/gowuwu"
)

const (
	maxBody  = 1 << 20
	maxBatch = 100
	pings    = 15 * time.Second
)

type handler struct {
	*server
	here  *gowuwu.Group
	once  sync.Once
	procs map[string]*gowuwu.Command
}

func (h *handler) load() error {
	h.build.Lock() // another request must not see an app that is still building
	defer h.build.Unlock()
	if err := h.here.Build(); err != nil {
		return err
	}
	h.once.Do(func() {
		h.procs = map[string]*gowuwu.Command{}
		for _, cmd := range h.here.Commands() {
			if name, ok := cmd.Exposed("trpc"); ok {
				h.procs[name] = cmd
			}
		}
	})
	return nil
}

// answer is one tRPC response, alone or in a batch.
type answer struct {
	Result *result  `json:"result,omitempty"`
	Error  *failure `json:"error,omitempty"`
	meta   map[string]string
}

type result struct {
	Data jsontext.Value `json:"data,omitempty"` // undefined without output
}

func (a answer) status() int {
	if a.Error != nil {
		return a.Error.Data.HTTPStatus
	}
	return 200
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	path := r.URL.Path[strings.LastIndexByte(r.URL.Path, '/')+1:]
	names, batch := []string{path}, q.Get("batch") == "1"
	if batch {
		names = strings.Split(path, ",")
	}
	kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	var bad error
	switch {
	case r.Method == http.MethodHead:
		w.WriteHeader(204)
		return
	case r.Method != http.MethodGet && r.Method != http.MethodPost:
		bad = errMethod
	case r.Method == http.MethodPost && kind != "application/json":
		bad = errBodyKind
	case len(names) > maxBatch:
		bad = errTooMany
	default:
		bad = h.load()
	}
	if bad != nil {
		a := answer{Error: failed(bad, "")}
		write(w, a, a.status())
		return
	}
	read := sync.OnceValues(func() ([]byte, error) { return readInput(w, r) })
	if cmd := h.procs[path]; cmd != nil && cmd.Stream && !batch && r.Method == http.MethodGet {
		h.subscribe(w, r, cmd, read)
		return
	}
	answers := make([]answer, len(names))
	if !batch {
		answers[0] = h.run(r, path, batch, read)
	} else {
		parts := sync.OnceValues(func() (all map[string]jsontext.Value, err error) {
			data, err := read()
			if err == nil && len(data) > 0 && json.Unmarshal(data, &all) != nil {
				err = errParse
			}
			return all, err
		})
		var calls sync.WaitGroup
		for i, name := range names {
			calls.Go(func() {
				answers[i] = h.run(r, name, batch, func() ([]byte, error) {
					all, err := parts()
					return all[strconv.Itoa(i)], err
				})
			})
		}
		calls.Wait()
	}
	status := answers[0].status()
	for _, a := range answers {
		if a.status() != status {
			status = http.StatusMultiStatus
		}
		for _, key := range slices.Sorted(maps.Keys(a.meta)) {
			if http.CanonicalHeaderKey(key) == "Set-Cookie" { // one for each call of the batch
				w.Header().Add(key, a.meta[key])
			} else {
				w.Header().Set(key, a.meta[key])
			}
		}
	}
	if batch {
		write(w, answers, status)
	} else {
		write(w, answers[0], status)
	}
}

func write(w http.ResponseWriter, v any, status int) {
	b, _ := gowuwu.JSON(v)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

func readInput(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	if r.Method == http.MethodGet {
		return []byte(r.URL.Query().Get("input")), nil
	}
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		return nil, errTooLarge
	} else if err != nil {
		return nil, errRead
	}
	return b, nil
}

// request reads the input only when a rule or the command needs it, so that rules run first.
func request(r *http.Request, fields []gowuwu.Field, input func() ([]byte, error)) gowuwu.Request {
	read := sync.OnceValues(func() (func(gowuwu.Field) (gowuwu.Raw, bool, error), error) {
		data, err := input()
		if err == nil && len(data) > 0 && !jsontext.Value(data).IsValid() {
			err = errParse // ReadJSON would say the same about valid JSON that isn't an object
		}
		if err != nil {
			return nil, err
		}
		return gowuwu.ReadJSON(data, fields), nil
	})
	return gowuwu.Request{Channel: "trpc", Meta: r.Header.Get, Read: func(f gowuwu.Field) (gowuwu.Raw, bool, error) {
		next, err := read()
		if err != nil {
			return gowuwu.Raw{}, false, err
		}
		return next(f)
	}}
}

func (h *handler) run(r *http.Request, name string, batch bool, input func() ([]byte, error)) (a answer) {
	cmd := h.procs[name]
	switch {
	case cmd == nil:
		return answer{Error: failed(gowuwu.NotFound(fmt.Sprintf("No procedure found on path %q", name)), name)}
	case cmd.Stream && batch:
		return answer{Error: failed(errBatch, name)}
	}
	if k, _ := cmd.Find[kind](); (k == mutation) != (r.Method == http.MethodPost) {
		return answer{Error: failed(errMethod, name)}
	}
	var mu sync.Mutex // a goroutine of the command can use SetMeta, also after the command
	meta := map[string]string{}
	req := request(r, cmd.Fields, input)
	req.SetMeta = func(key, value string) {
		mu.Lock()
		defer mu.Unlock()
		meta[key] = value
	}
	err := cmd.Run(r.Context(), req, func(out any) (err error) {
		defer func() { // Run doesn't protect send here, and this can be a batch's goroutine
			if p := recover(); p != nil {
				err = fmt.Errorf("panic: %v\n%s", p, debug.Stack())
			}
		}()
		a.Result = &result{}
		if cmd.Out != nil {
			a.Result.Data, err = gowuwu.JSON(out)
		}
		return err
	})
	if err != nil {
		a = answer{Error: failed(err, name)}
	}
	mu.Lock()
	defer mu.Unlock()
	a.meta = maps.Clone(meta)
	return a
}

// ---- subscriptions -----------------------------------------------------------

// subscribe answers before the command runs. So SetMeta does nothing, and every error is an
// event: EventSource can't show an error status to the client anyway.
func (h *handler) subscribe(w http.ResponseWriter, r *http.Request, cmd *gowuwu.Command, input func() ([]byte, error)) {
	ctx, cancel := context.WithCancel(r.Context())
	defer context.AfterFunc(h.live, cancel)()
	s := &events{w: w, c: http.NewResponseController(w)}
	_ = s.c.SetWriteDeadline(time.Time{})
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("X-Accel-Buffering", "no")
	if s.send("connected", "", []byte("{}")) != nil {
		cancel()
	}
	var pinger sync.WaitGroup
	pinger.Go(func() {
		for t := time.NewTicker(pings); ; {
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-t.C:
				if s.send("ping", "", nil) != nil {
					cancel()
				}
			}
		}
	})
	defer pinger.Wait()
	defer cancel()

	// The client always adds lastEventId when it connects again. ReadJSON must accept it.
	fields := append(slices.Clone(cmd.Fields), gowuwu.Field{Name: lastEventID})
	if slices.ContainsFunc(cmd.Fields, func(f gowuwu.Field) bool { return f.Name == lastEventID }) {
		fields = cmd.Fields
	}
	req := request(r, fields, input)
	read := req.Read
	req.Read = func(f gowuwu.Field) (gowuwu.Raw, bool, error) {
		raw, ok, err := read(f)
		if id := r.Header.Get("Last-Event-ID"); err == nil && f.Name == lastEventID && id != "" {
			return gowuwu.Raw{Text: []string{id}}, true, nil
		}
		return raw, ok, err
	}
	// EventSource can't send headers, so tRPC clients use connectionParams. Only this one is
	// safe here: a proxy may set the others, and commands may trust them.
	var params map[string]string
	_ = json.Unmarshal([]byte(r.URL.Query().Get("connectionParams")), &params)
	req.Meta = func(key string) string {
		if v := r.Header.Get(key); v != "" || !strings.EqualFold(key, "Authorization") {
			return v
		}
		for name, v := range params {
			if strings.EqualFold(name, key) {
				return v
			}
		}
		return ""
	}
	err := cmd.Run(ctx, req, func(item any) error {
		var id string
		if t, ok := item.(Tracked); ok {
			if id = t.EventID(); id == "" || strings.ContainsAny(id, "\r\n\x00") {
				return fmt.Errorf("trpc: %T has the event ID %q, which can't be sent", item, id)
			}
		}
		b, err := gowuwu.JSON(item)
		if err != nil {
			return err
		}
		return s.send("", id, b)
	})
	switch {
	case ctx.Err() != nil: // the client left or the app is stopping. It can connect again
	case err == nil:
		_ = s.send("return", "", nil)
	default:
		path, _ := cmd.Exposed("trpc")
		b, _ := gowuwu.JSON(failed(err, path))
		_ = s.send("serialized-error", "", b)
	}
}

type events struct {
	mu sync.Mutex // for the pings
	w  http.ResponseWriter
	c  *http.ResponseController
}

func (s *events) send(event, id string, data []byte) error {
	var b strings.Builder
	if event != "" {
		fmt.Fprintf(&b, "event: %s\n", event)
	}
	fmt.Fprintf(&b, "data: %s\n", data)
	if id != "" {
		fmt.Fprintf(&b, "id: %s\n", id)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := io.WriteString(s.w, b.String()+"\n"); err != nil {
		return err
	}
	err := s.c.Flush()
	if errors.Is(err, http.ErrNotSupported) {
		slog.Warn("trpc: this server can't stream", "error", err)
		return nil
	}
	return err
}
