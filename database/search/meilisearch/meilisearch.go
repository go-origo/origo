// Package meilisearch is the Meilisearch driver of origo/database/search, on
// net/http. Register it in bootstrap and select it in the environment:
//
//	import _ "github.com/go-origo/origo/database/search/meilisearch" // in bootstrap
//
//	SEARCH_DRIVER=meilisearch
//	SEARCH_URL=https://:KEY@search.example.com
//
// The key is the password of the URL, percent-encoded when it has reserved
// characters. It needs the actions search, documents.*, indexes.*, settings.*
// and tasks.get on the indexes of the app, so give it an API key made for the
// app, not the master key.
//
// Run search:index on every deployment: Meilisearch refuses to filter or sort by
// an attribute it was not told of. The command puts the sort rule before the
// others, so that OrderBy replaces relevance.
//
// Meilisearch applies changes in the background, in order: a search may miss a
// write for a moment. Only the commands wait. It matches words by their start,
// and with typos, whether a field is tagged text or prefix. Filters
// and orders do not tell all integers above 2^53 apart, such as snowflake IDs: give
// those a type with MarshalText, which the index holds as text, to filter by them.
// A string key may hold only letters, digits, - and _: a row with another key is
// saved but not indexed, and the log and search:import name it.
//
// Errors hold the status and the error code of Meilisearch, never its message,
// which may quote a document, or the URL.
package meilisearch

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-origo/origo/database/search"
)

// Driver connects origo/database/search to Meilisearch. Importing the package registers it.
var Driver = search.RegisterDriver(search.Driver{Name: "meilisearch", Open: open, Validate: validate, Deploy: deploy})

const (
	// timeout bounds each request of a command. Those of the app end after
	// search.Config.Timeout.
	timeout = 30 * time.Second
	keyRule = "Meilisearch accepts 1 to 511 letters, digits, - and _"
	// maxAnswer bounds an answer: a page of keys or the settings of an index.
	maxAnswer = 16 << 20
	pollEvery = 50 * time.Millisecond

	indexNotFound = "index_not_found"
)

type engine struct {
	base   string
	key    string
	client *http.Client
}

func parse(rawURL string) (*url.URL, string, error) {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.RawQuery != "" || u.Fragment != "" || u.User.Username() != "" {
		return nil, "", errors.New("SEARCH_URL must be https://:KEY@host[:port][/path], with the key percent-encoded")
	}
	key, _ := u.User.Password()
	if strings.ContainsFunc(key, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return nil, "", errors.New("the key of SEARCH_URL has a character that no key has")
	}
	u.User = nil
	return u, key, nil
}

func validate(rawURL string) error {
	_, _, err := parse(rawURL)
	return err
}

func open(rawURL string) (search.Engine, error) {
	u, key, err := parse(rawURL)
	if err != nil {
		return nil, err
	}
	return &engine{base: strings.TrimSuffix(u.String(), "/"), key: key, client: &http.Client{
		Timeout: timeout,
		// The address answers itself: a redirect would take the documents elsewhere.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func deploy(rawURL string) []string {
	u, key, err := parse(rawURL)
	if err != nil {
		return nil
	}
	var warnings []string
	ip := net.ParseIP(u.Hostname())
	if u.Scheme == "http" && u.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback()) {
		warnings = append(warnings, "SEARCH_URL has no TLS: the key and the documents travel in clear text")
	}
	if key == "" {
		warnings = append(warnings, "SEARCH_URL has no key: anyone who reaches Meilisearch can read and change the indexes")
	}
	return warnings
}

// apiError is an answer that is not a success.
type apiError struct {
	what   string
	status int
	code   string
}

func (e *apiError) Error() string {
	msg := "meilisearch: " + e.what + ": HTTP " + strconv.Itoa(e.status)
	if e.code != "" {
		msg += ", " + e.code
	}
	switch e.code {
	case "invalid_search_filter", "invalid_search_sort":
		msg += ": run search:index to send the search tags of the model"
	}
	return msg
}

// Unwrap makes an answer that may be better later match search.ErrUnavailable.
func (e *apiError) Unwrap() error {
	if e.status >= 500 || e.status == http.StatusTooManyRequests || e.status == http.StatusRequestTimeout {
		return search.ErrUnavailable
	}
	return nil
}

func hasCode(err error, code string) bool {
	e, ok := errors.AsType[*apiError](err)
	return ok && code != "" && e.code == code
}

// errorCode returns code when it looks like one of Meilisearch's, so that a proxy
// in front of it cannot write to the logs.
func errorCode(code string) string {
	if len(code) > 64 || strings.Trim(code, "abcdefghijklmnopqrstuvwxyz_") != "" {
		return ""
	}
	return code
}

// call sends body to path and decodes the answer into out, if not nil. what says
// in an error what the request was for.
func (e *engine) call(ctx context.Context, what, method, path string, body, out any) error {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			// The error may quote a document.
			return fmt.Errorf("meilisearch: %s: a value has no JSON form", what)
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, e.base+path, r)
	if err != nil {
		return fmt.Errorf("meilisearch: %s: invalid request", what)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if e.key != "" {
		req.Header.Set("Authorization", "Bearer "+e.key)
	}
	res, err := e.client.Do(req)
	if err != nil {
		return failed(ctx, what, err)
	}
	defer func() { _ = res.Body.Close() }()
	answer, err := io.ReadAll(io.LimitReader(res.Body, maxAnswer+1))
	if err != nil {
		return failed(ctx, what, err)
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		var problem struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(answer, &problem)
		return &apiError{what: what, status: res.StatusCode, code: errorCode(problem.Code)}
	}
	if len(answer) > maxAnswer || json.Unmarshal(answer, out) != nil {
		return fmt.Errorf("meilisearch: %s: the answer is not one of Meilisearch: check SEARCH_URL", what)
	}
	return nil
}

// failed returns the error of a request without an answer.
func failed(ctx context.Context, what string, err error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("meilisearch: %s: %w", what, ctx.Err())
	}
	// url.Error quotes the URL.
	if u, ok := errors.AsType[*url.Error](err); ok {
		err = u.Err
	}
	return fmt.Errorf("meilisearch: %s: %w: %w", what, search.ErrUnavailable, err)
}

type task struct {
	Task   int64  `json:"taskUid"`
	Status string `json:"status"`
	Error  *struct {
		Code string `json:"code"`
	} `json:"error"`
}

// change sends a request that Meilisearch answers with a task, and waits for the
// task when ctx says so. A task that fails with the code except is a success.
func (e *engine) change(ctx context.Context, what, method, path string, body any, except string) error {
	var t task
	if err := e.call(ctx, what, method, path, body, &t); err != nil {
		if hasCode(err, except) {
			return nil
		}
		return err
	}
	if !search.Waits(ctx) {
		return nil
	}
	route := "/tasks/" + strconv.FormatInt(t.Task, 10)
	for {
		t = task{}
		if err := e.call(ctx, what, http.MethodGet, route, nil, &t); err != nil {
			return err
		}
		switch t.Status {
		case "succeeded":
			return nil
		case "failed", "canceled":
			code := t.Status
			if t.Error != nil {
				code = errorCode(t.Error.Code)
			}
			if except != "" && code == except {
				return nil
			}
			return fmt.Errorf("meilisearch: %s: the task ended with %s", what, code)
		}
		select {
		case <-ctx.Done():
			return failed(ctx, what, ctx.Err())
		case <-time.After(pollEvery):
		}
	}
}

func path(name, rest string) string { return "/indexes/" + url.PathEscape(name) + rest }

func (e *engine) Upsert(ctx context.Context, index *search.Index, documents []search.Document) error {
	body := make([]map[string]any, 0, len(documents))
	var refused []any
	for _, d := range documents {
		if accepts(d.Key) {
			body = append(body, d.Values)
		} else {
			refused = append(refused, d.Key)
		}
	}
	if len(body) > 0 {
		if err := e.add(ctx, index, body); err != nil {
			return err
		}
	}
	if len(refused) > 0 {
		return &search.KeyError{Keys: refused, Rule: keyRule}
	}
	return nil
}

// accepts reports whether Meilisearch takes key as the ID of a document. One that
// it does not take fails the documents sent with it.
func accepts(key any) bool {
	s, ok := key.(string)
	return !ok || s != "" && len(s) <= 511 &&
		strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-") == ""
}

func (e *engine) add(ctx context.Context, index *search.Index, body []map[string]any) error {
	return e.change(ctx, "add documents", http.MethodPost, path(index.Name, "/documents?primaryKey="+url.QueryEscape(index.Key.Column)), body, "")
}

func (e *engine) Delete(ctx context.Context, index *search.Index, keys []any) error {
	keys = slices.DeleteFunc(slices.Clone(keys), func(key any) bool { return !accepts(key) })
	if len(keys) == 0 {
		return nil
	}
	return e.change(ctx, "delete documents", http.MethodPost, path(index.Name, "/documents/delete-batch"), keys, indexNotFound)
}

func (e *engine) Flush(ctx context.Context, index *search.Index) error {
	return e.change(ctx, "delete all documents", http.MethodDelete, path(index.Name, "/documents"), nil, indexNotFound)
}

func (e *engine) DeleteIndex(ctx context.Context, name string) (bool, error) {
	// Meilisearch accepts the deletion of a missing index and fails its task.
	var found struct{}
	if err := e.call(ctx, "read the index", http.MethodGet, path(name, ""), nil, &found); err != nil {
		if hasCode(err, indexNotFound) {
			return false, nil
		}
		return false, err
	}
	return true, e.change(ctx, "delete the index", http.MethodDelete, path(name, ""), nil, indexNotFound)
}

func (e *engine) SyncIndex(ctx context.Context, index *search.Index) error {
	ctx = search.WithWait(ctx)
	var current struct {
		RankingRules []string `json:"rankingRules"`
	}
	read := func() error {
		return e.call(ctx, "read the settings", http.MethodGet, path(index.Name, "/settings"), nil, &current)
	}
	err := read()
	if hasCode(err, indexNotFound) {
		create := map[string]any{"uid": index.Name, "primaryKey": index.Key.Column}
		// Another process may create it first.
		if err := e.change(ctx, "create the index", http.MethodPost, "/indexes", create, "index_already_exists"); err != nil {
			return err
		}
		err = read()
	}
	if err != nil {
		return err
	}
	return e.change(ctx, "update the settings", http.MethodPatch, path(index.Name, "/settings"), settings(index, current.RankingRules), "")
}

// settings returns what the search tags say: the searchable attributes from the
// heaviest, which rank in that order, and the filterable and sortable ones. The
// rules the app added to Meilisearch itself stay.
func settings(index *search.Index, rules []string) map[string]any {
	text := index.Text()
	slices.SortStableFunc(text, func(a, b search.Field) int { return b.Weight - a.Weight })
	var searchable []string
	for _, f := range text {
		searchable = append(searchable, f.Column)
	}
	filterable, sortable := []string{index.Key.Column}, []string{index.Key.Column}
	for _, f := range index.Fields {
		if f.Column == index.Key.Column {
			continue
		}
		if f.Filter {
			filterable = append(filterable, f.Column)
		}
		if f.Sort {
			sortable = append(sortable, f.Column)
		}
	}
	return map[string]any{
		"searchableAttributes": searchable,
		"filterableAttributes": filterable,
		"sortableAttributes":   sortable,
		"rankingRules":         append([]string{"sort"}, slices.DeleteFunc(rules, func(r string) bool { return r == "sort" })...),
	}
}

func (e *engine) Search(ctx context.Context, index *search.Index, request search.Request) (search.Hits, error) {
	body := map[string]any{"q": request.Terms, "attributesToRetrieve": []string{index.Key.Column}}
	if filter := filters(request.Filters); filter != "" {
		body["filter"] = filter
	}
	if len(request.Orders) > 0 {
		orders := request.Orders
		if !slices.ContainsFunc(orders, func(o search.Order) bool { return o.Column == index.Key.Column }) {
			orders = append(slices.Clip(orders), search.Order{Column: index.Key.Column, Desc: true})
		}
		sort := make([]string, len(orders))
		for i, o := range orders {
			sort[i] = o.Column + ":asc"
			if o.Desc {
				sort[i] = o.Column + ":desc"
			}
		}
		body["sort"] = sort
	}
	// Only pages have an exact total.
	if request.Count && request.Offset%request.Limit == 0 {
		body["page"], body["hitsPerPage"] = request.Offset/request.Limit+1, request.Limit
	} else {
		body["offset"], body["limit"] = request.Offset, request.Limit
	}
	var found struct {
		Hits      []map[string]jsontext.Value `json:"hits"`
		Total     *int64                      `json:"totalHits"`
		Estimated int64                       `json:"estimatedTotalHits"`
	}
	if err := e.call(ctx, "search", http.MethodPost, path(index.Name, "/search"), body, &found); err != nil {
		if hasCode(err, indexNotFound) {
			return search.Hits{Missing: true}, nil
		}
		return search.Hits{}, err
	}
	hits := search.Hits{Keys: make([]string, len(found.Hits)), Total: found.Estimated}
	if found.Total != nil {
		hits.Total = *found.Total
	}
	for i, hit := range found.Hits {
		key := hit[index.Key.Column]
		if json.Unmarshal(key, &hits.Keys[i]) != nil {
			// A number, which the key's type parses.
			hits.Keys[i] = key.String()
		}
	}
	return hits, nil
}

// filters returns the filter expression of filters, or "" without any.
func filters(filters []search.Filter) string {
	operators := map[search.Op]string{
		search.Equal: "=", search.NotEqual: "!=", search.Less: "<", search.LessOrEqual: "<=",
		search.Greater: ">", search.GreaterOrEqual: ">=", search.In: "IN", search.NotIn: "NOT IN",
	}
	conditions := make([]string, len(filters))
	for i, f := range filters {
		value := ""
		switch {
		case f.Op == search.In || f.Op == search.NotIn:
			list := make([]string, len(f.Values))
			for j, v := range f.Values {
				list[j] = literal(v)
			}
			value = operators[f.Op] + " [" + strings.Join(list, ", ") + "]"
		case f.Value != nil:
			value = operators[f.Op] + " " + literal(f.Value)
		case f.Op == search.NotEqual:
			value = "IS NOT NULL"
		default:
			value = "IS NULL"
		}
		conditions[i] = quote(f.Column) + " " + value
		if f.Op == search.NotIn || f.Op == search.NotEqual && f.Value != nil {
			// As in SQL, null does not differ from a value.
			conditions[i] += " AND " + quote(f.Column) + " IS NOT NULL"
		}
	}
	return strings.Join(conditions, " AND ")
}

var escaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`)

func quote(s string) string { return `"` + escaper.Replace(s) + `"` }

// literal returns v as a value of a filter. Whatever is not a number or a bool is
// a quoted string, which nothing in it can end.
func literal(v any) string {
	switch v := v.(type) {
	case int64:
		return strconv.FormatInt(v, 10)
	case uint64:
		return strconv.FormatUint(v, 10)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(v)
	}
	return quote(fmt.Sprint(v))
}
