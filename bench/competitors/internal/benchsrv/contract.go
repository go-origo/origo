package benchsrv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"
)

// Duration is a time.Duration that encodes and decodes as a Go duration string
// in JSON and text payloads.
type Duration time.Duration

// MarshalJSON encodes d as a quoted Go duration string.
func (d Duration) MarshalJSON() ([]byte, error) {
	return strconv.AppendQuote(nil, time.Duration(d).String()), nil
}

// UnmarshalJSON decodes a quoted Go duration string into d.
func (d *Duration) UnmarshalJSON(data []byte) error {
	if len(data) == 0 || data[0] != '"' {
		return errors.New("duration must be a JSON string")
	}
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return fmt.Errorf("duration must be a JSON string: %w", err)
	}
	parsed, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	*d = Duration(parsed)
	return nil
}

// MarshalText implements encoding.TextMarshaler.
func (d Duration) MarshalText() ([]byte, error) {
	return []byte(time.Duration(d).String()), nil
}

// UnmarshalText implements encoding.TextUnmarshaler.
func (d *Duration) UnmarshalText(text []byte) error {
	parsed, err := time.ParseDuration(string(text))
	if err != nil {
		return err
	}
	*d = Duration(parsed)
	return nil
}

// JobPage is the response body for GET /jobs/{id}.
type JobPage struct {
	ID    string `json:"id"`
	Limit int    `json:"limit"`
}

// JobCreateIn is the request/response body for POST /jobs using benchsrv.Duration.
type JobCreateIn struct {
	Name     string   `json:"name" binding:"required,min=3,max=64"`
	Delay    Duration `json:"delay"`
	Priority int      `json:"priority" binding:"gte=1,lte=5"`
}

// JobCreateStd is the request/response body for POST /jobs using stdlib
// time.Duration with encoding/json/v2 duration string marshalers.
type JobCreateStd struct {
	Name     string        `json:"name"`
	Delay    time.Duration `json:"delay"`
	Priority int           `json:"priority"`
}

// Item is an entry returned by /list and /echo/large.
type Item struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

// LargePayload is the request/response body for POST /echo/large.
type LargePayload struct {
	Items []Item `json:"items"`
}

// MiddlewareResult is the response body for GET /mw/{id}.
type MiddlewareResult struct {
	Job   string `json:"job"`
	Depth int    `json:"depth"`
}

// JobMissingProblem is the RFC 9457 error body for GET /errors/{id}.
type JobMissingProblem struct {
	Type   string `json:"type"`
	Title  string `json:"title"`
	Status int    `json:"status"`
	Code   string `json:"code"`
	ID     string `json:"id"`
}

// NewJobMissingProblem returns the canonical 404 problem payload for id.
func NewJobMissingProblem(id string) JobMissingProblem {
	return JobMissingProblem{
		Type:   "about:blank",
		Title:  "Not Found",
		Status: 404,
		Code:   "job_missing",
		ID:     id,
	}
}

// DepthKey identifies the middleware depth value in request contexts.
type DepthKey struct{}

// DepthFromContext reads the accumulated middleware depth from ctx.
func DepthFromContext(ctx context.Context) int {
	depth, _ := ctx.Value(DepthKey{}).(int)
	return depth
}

// ContextWithDepth returns a derived context carrying depth under DepthKey.
func ContextWithDepth(ctx context.Context, depth int) context.Context {
	return context.WithValue(ctx, DepthKey{}, depth)
}

// ValidateJobCreate enforces the POST /jobs input constraints.
func ValidateJobCreate(name string, delay time.Duration, priority int) error {
	if len(name) < 3 || len(name) > 64 {
		return errors.New("name length must be between 3 and 64")
	}
	if delay < 10*time.Millisecond || delay > time.Minute {
		return errors.New("delay must be between 10ms and 1m")
	}
	if priority < 1 || priority > 5 {
		return errors.New("priority must be between 1 and 5")
	}
	return nil
}

// ValidateListN enforces the GET /list n query bounds.
func ValidateListN(n int) error {
	if n < 1 || n > 1000 {
		return errors.New("n must be between 1 and 1000")
	}
	return nil
}

// MakeItems constructs n benchmark items.
func MakeItems(n int) []Item {
	items := make([]Item, n)
	for i := range items {
		items[i] = Item{ID: i, Name: "benchmark item"}
	}
	return items
}

// ParseQueryInt parses an optional integer query string (empty yields 0).
func ParseQueryInt(raw string) (int, error) {
	if raw == "" {
		return 0, nil
	}
	return strconv.Atoi(raw)
}
