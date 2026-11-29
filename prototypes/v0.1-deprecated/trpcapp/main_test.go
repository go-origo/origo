package main

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"example.com/auth"
	"example.com/lang"
	trpc "example.com/trpchttp"
	"github.com/gowuwu/gowuwu"
)

func handler(t *testing.T, todos *Todos) http.Handler {
	t.Helper()
	h, err := newApp(todos).Handler()
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func do(h http.Handler, method, target, body string, header ...string) (int, string, http.Header) {
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	if method == "POST" {
		r.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Code, w.Body.String(), w.Header()
}

func q(s string) string { return url.QueryEscape(s) }

// check compares JSON, or the whole text if want isn't JSON.
func check(t *testing.T, code int, got string, wantCode int, want string) {
	t.Helper()
	var a, b any
	same := got == want
	if json.Unmarshal([]byte(got), &a) == nil && json.Unmarshal([]byte(want), &b) == nil {
		same = fmt.Sprint(a) == fmt.Sprint(b)
	}
	if code != wantCode || !same {
		t.Errorf("got  %d %s\nwant %d %s", code, got, wantCode, want)
	}
}

const milk = `{"id":1,"title":"Milk","by":"ada","lang":"it","due":null}`

func TestWire(t *testing.T) {
	h := handler(t, newTodos())
	ada := []string{"Authorization", "ada", "Accept-Language", "it"}
	for _, x := range []struct {
		method, target, body string
		header               []string
		code                 int
		want                 string
	}{
		{"GET", "/trpc/todos.list", "", nil, 200, `{"result":{"data":[]}}`},
		{"POST", "/trpc/todos.create", `{"title":" Milk "}`, ada, 200, `{"result":{"data":` + milk + `}}`}, // InTransform and c.Ext()
		{"GET", "/trpc/todos.get?input=" + q(`{"id":1}`), "", nil, 200, `{"result":{"data":` + milk + `}}`},
		{"POST", "/trpc/todos.clear", "", nil, 200, `{"result":{}}`},
		{"GET", "/trpc/todos.get?input=" + q(`{"id":1}`), "", nil, 404,
			`{"error":{"message":"todo not found","code":-32004,"data":{"code":"NOT_FOUND","httpStatus":404,"path":"todos.get"}}}`},
		{"GET", "/trpc/todos.get", "", nil, 400,
			`{"error":{"message":"the input is not valid","code":-32600,"data":{"code":"BAD_REQUEST","httpStatus":400,"path":"todos.get","fields":[{"field":"id","message":"is required"}]}}}`},
		{"GET", "/trpc/todos.get?input=%7B", "", nil, 400,
			`{"error":{"message":"the input is not valid JSON","code":-32700,"data":{"code":"PARSE_ERROR","httpStatus":400,"path":"todos.get"}}}`},
		{"GET", "/trpc/todos.get?input=1", "", nil, 400,
			`{"error":{"message":"the input must be a valid JSON object","code":-32600,"data":{"code":"BAD_REQUEST","httpStatus":400,"path":"todos.get"}}}`},
		{"POST", "/trpc/todos.create", `{"no":1}`, nil, 401, // the rule comes before the input
			`{"error":{"message":"sign in first","code":-32001,"data":{"code":"UNAUTHORIZED","httpStatus":401,"path":"todos.create"}}}`},
		{"POST", "/trpc/todos.list", "", nil, 405,
			`{"error":{"message":"use GET for queries and subscriptions, and POST for mutations","code":-32005,"data":{"code":"METHOD_NOT_SUPPORTED","httpStatus":405,"path":"todos.list"}}}`},
		{"GET", "/trpc/nope", "", nil, 404,
			`{"error":{"message":"No procedure found on path \"nope\"","code":-32004,"data":{"code":"NOT_FOUND","httpStatus":404,"path":"nope"}}}`},
		{"POST", "/trpc/todos.clear", "", []string{"Content-Type", "text/plain"}, 415,
			`{"error":{"message":"send JSON","code":-32015,"data":{"code":"UNSUPPORTED_MEDIA_TYPE","httpStatus":415}}}`},
		{"POST", "/trpc/todos.create", strings.Repeat(" ", 1<<20+1), ada, 413,
			`{"error":{"message":"the body is too large","code":-32013,"data":{"code":"PAYLOAD_TOO_LARGE","httpStatus":413,"path":"todos.create"}}}`},
		{"HEAD", "/trpc/todos.list", "", nil, 204, ""},

		{"POST", "/trpc/todos.create,todos.create?batch=1", `{"0":{"title":"Milk"},"1":{"title":""}}`, ada, 207,
			`[{"result":{"data":` + milk + `}},{"error":{"message":"the input is not valid","code":-32600,"data":{"code":"BAD_REQUEST","httpStatus":400,"path":"todos.create","fields":[{"field":"title","message":"is required"}]}}}]`},
		{"GET", "/trpc/todos.get,todos.list?batch=1&input=" + q(`{"0":{"id":1}}`), "", nil, 200,
			`[{"result":{"data":` + milk + `}},{"result":{"data":[` + milk + `]}}]`},
		{"GET", "/trpc/todos.list%2Cnope?batch=1", "", nil, 207,
			`[{"result":{"data":[` + milk + `]}},{"error":{"message":"No procedure found on path \"nope\"","code":-32004,"data":{"code":"NOT_FOUND","httpStatus":404,"path":"nope"}}}]`},
		{"GET", "/trpc/todos.watch?batch=1", "", nil, 400,
			`[{"error":{"message":"a subscription can't be in a batch","code":-32600,"data":{"code":"BAD_REQUEST","httpStatus":400,"path":"todos.watch"}}}]`},
		{"GET", "/todos/1", "", nil, 200, milk}, // the same command on web
	} {
		code, got, _ := do(h, x.method, x.target, x.body, x.header...)
		t.Log(x.method, x.target, code, got)
		check(t, code, got, x.code, x.want)
	}
}

func TestWebStatusOnError(t *testing.T) {
	todos := newTodos()
	todos.list = make([]Todo, 5)
	h := handler(t, todos)
	code, got, _ := do(h, "POST", "/trpc/todos.create", `{"title":"x"}`, "Authorization", "ada")
	check(t, code, got, 402, `{"error":{"message":"buy more space","code":-32002,"data":{"code":"PAYMENT_REQUIRED","httpStatus":402,"path":"todos.create"}}}`)
	if code, _, _ = do(h, "POST", "/todos", `{"title":"x"}`, "Authorization", "ada"); code != 402 {
		t.Error("web", code)
	}
}

// ---- without web ---------------------------------------------------------------

type Plain struct {
	gowuwu.App[Plain]
	trpc.Procedures[Plain]
	auth.Auth[Plain]
	lang.Langs[Plain]
}

type Nums struct{}
type Num struct{ N int }

func (Nums) Double(c *gowuwu.Ctx[Num]) (int, error) { return c.In.N * 2, nil }
func (Nums) Lang(c *gowuwu.AppCtx[Plain, gowuwu.NoInput]) (string, error) {
	c.SetMeta("Set-Cookie", "lang="+c.Ext().Lang())
	return c.Channel() + " " + c.Ext().MustUser().Name, nil
}

func TestPlainHandler(t *testing.T) {
	app := gowuwu.NewApp[Plain](auth.Config{FindUser: findUser})
	g := app.Group()
	g.Add(Nums{}.Double).Name("double").Query()
	app.Add(Nums{}.Lang).Name("lang").Query()
	all, some := app.TRPCHandler(), g.TRPCHandler() // no Build: the first requests do it
	var calls sync.WaitGroup
	for range 20 {
		calls.Go(func() {
			code, got, h := do(all, "GET", "/any/prefix/double,lang,lang?batch=1&input="+q(`{"0":{"n":21}}`), "", "Authorization", "ada")
			check(t, code, got, 200, `[{"result":{"data":42}},{"result":{"data":"trpc ada"}},{"result":{"data":"trpc ada"}}]`)
			if len(h.Values("Set-Cookie")) != 2 {
				t.Error(h)
			}
		})
		calls.Go(func() {
			if code, _, _ := do(some, "GET", "/lang", ""); code != 404 { // only its own group
				t.Error(code)
			}
		})
	}
	calls.Wait()
	code, got, _ := do(all, "GET", "/lang,lang?batch=1", "") // MustUser in a batch's goroutine
	one := `{"error":{"message":"sign in first","code":-32001,"data":{"code":"UNAUTHORIZED","httpStatus":401,"path":"lang"}}}`
	check(t, code, got, 401, "["+one+","+one+"]")
	code, got, _ = do(all, "GET", "/"+strings.Repeat("x,", 100)+"x?batch=1", "")
	check(t, code, got, 400, `{"error":{"message":"the batch has too many calls","code":-32600,"data":{"code":"BAD_REQUEST","httpStatus":400}}}`)
	code, got, _ = do(all, "GET", "/double,lang?batch=1&input=%7B", "", "Authorization", "ada")
	check(t, code, got, 207, `[{"error":{"message":"the input is not valid JSON","code":-32700,"data":{"code":"PARSE_ERROR","httpStatus":400,"path":"double"}}},{"result":{"data":"trpc ada"}}]`)
}

type Bomb struct{}

func (Bomb) MarshalJSON() ([]byte, error) { panic("boom") }

func explode(*gowuwu.Ctx[gowuwu.NoInput]) (Bomb, error) { return Bomb{}, nil }

func TestPanicInJSON(t *testing.T) {
	app := gowuwu.NewApp[Plain](auth.Config{FindUser: findUser})
	app.Add(explode).Query()
	code, got, _ := do(app.TRPCHandler(), "GET", "/explode,explode?batch=1", "")
	one := `{"error":{"message":"internal error","code":-32603,"data":{"code":"INTERNAL_SERVER_ERROR","httpStatus":500,"path":"explode"}}}`
	check(t, code, got, 500, "["+one+","+one+"]")
}

type badSub struct{ LastEventID string }

func notStream(*gowuwu.Ctx[gowuwu.NoInput]) (int, error) { return 0, nil }
func badID(*gowuwu.Ctx[badSub]) (gowuwu.Stream[int], error) {
	return func(func(int, error) bool) {}, nil
}

func TestMistakes(t *testing.T) {
	app := gowuwu.NewApp[Plain](auth.Config{FindUser: findUser})
	app.Add(notStream).Subscription()
	app.Add(badID).Subscription()
	app.Add(notStream).Name("a,b").Query().Mutation()
	app.Query()
	err := app.Build()
	t.Log(err)
	for _, want := range []string{
		"a gowuwu.Stream needs Subscription",
		"badSub.lastEventID must be a string with the tag",
		`the name "a,b" can't have , or /`,
		"Mutation can't be used here, because Query already sets it at",
		"Query must be called on a command, after Add",
	} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Error("missing:", want)
		}
	}
}

// ---- subscriptions -------------------------------------------------------------

func events(t *testing.T, ctx context.Context, target string, header ...string) (next func() string) {
	t.Helper()
	r, _ := http.NewRequestWithContext(ctx, "GET", target, nil)
	for i := 0; i < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { res.Body.Close() })
	if ct := res.Header.Get("Content-Type"); res.StatusCode != 200 || ct != "text/event-stream" {
		t.Fatal(res.StatusCode, ct)
	}
	lines := bufio.NewScanner(res.Body)
	return func() string {
		var e []string
		for lines.Scan() && lines.Text() != "" {
			e = append(e, lines.Text())
		}
		return strings.Join(e, "|")
	}
}

func TestSubscription(t *testing.T) {
	for _, mount := range []string{"web", "plain"} {
		t.Run(mount, func(t *testing.T) {
			todos := newTodos()
			app := newApp(todos)
			h := app.TRPCHandler()
			if mount == "web" {
				var err error
				if h, err = app.Handler(); err != nil {
					t.Fatal(err)
				}
			}
			srv := httptest.NewServer(h)
			defer srv.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			params := "?connectionParams=" + q(`{"authorization":"ada"}`)
			add := func(title string) {
				r, _ := http.NewRequest("POST", srv.URL+"/trpc/todos.create", strings.NewReader(`{"title":"`+title+`"}`))
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("Authorization", "ada")
				if res, err := http.DefaultClient.Do(r); err != nil || res.StatusCode != 200 {
					t.Fatal(res, err)
				}
			}
			is := func(got, want string) {
				t.Helper()
				t.Log(got)
				if got != want {
					t.Errorf("got %s\nwant %s", got, want)
				}
			}
			item := func(id int, title string) string {
				return fmt.Sprintf(`data: {"id":%d,"title":"%s","by":"ada","lang":"en","due":null}|id: %d`, id, title, id)
			}
			next := events(t, ctx, srv.URL+"/trpc/todos.watch"+params)
			is(next(), "event: connected|data: {}") // before any item
			add("one")
			is(next(), item(1, "one"))
			add("two")
			is(next(), item(2, "two"))
			again := events(t, ctx, srv.URL+"/trpc/todos.watch"+params, "Last-Event-ID", "1")
			again()
			is(again(), item(2, "two"))
			again = events(t, ctx, srv.URL+"/trpc/todos.watch"+params+"&input="+q(`{"lastEventId":"1"}`))
			again()
			is(again(), item(2, "two"))
			no := events(t, ctx, srv.URL+"/trpc/todos.watch")
			no()
			is(no(), `event: serialized-error|data: {"message":"sign in first","code":-32001,"data":{"code":"UNAUTHORIZED","httpStatus":401,"path":"todos.watch"}}`)
		})
	}
}

type Count struct{ To int }

func count(c *gowuwu.Ctx[Count]) (gowuwu.Stream[int], error) {
	return func(yield func(int, error) bool) {
		for i := range c.In.To {
			if !yield(i, nil) {
				return
			}
		}
		if c.In.To == 2 {
			yield(0, gowuwu.Unavailable("try later"))
		}
	}, nil
}

func TestSubscriptionEnds(t *testing.T) {
	app := gowuwu.NewApp[Plain](auth.Config{FindUser: findUser})
	app.Add(count).Subscription()
	// lastEventId is accepted even if the command doesn't have it.
	_, got, _ := do(app.TRPCHandler(), "GET", "/count?input="+q(`{"to":1,"lastEventId":"7"}`), "")
	check(t, 0, got, 0, "event: connected\ndata: {}\n\ndata: 0\n\nevent: return\ndata: \n\n")
	_, got, _ = do(app.TRPCHandler(), "GET", "/count?input="+q(`{"to":2}`), "")
	check(t, 0, got, 0, "event: connected\ndata: {}\n\ndata: 0\n\ndata: 1\n\nevent: serialized-error\n"+
		`data: {"message":"try later","code":-32603,"data":{"code":"SERVICE_UNAVAILABLE","httpStatus":503,"path":"count"}}`+"\n\n")
}

func sleepy(c *gowuwu.Ctx[gowuwu.NoInput]) (gowuwu.Stream[int], error) {
	return func(yield func(int, error) bool) {
		select {
		case <-c.Done():
		case <-time.After(40 * time.Second):
			yield(1, nil)
		}
	}, nil
}

func TestPing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app := gowuwu.NewApp[Plain](auth.Config{FindUser: findUser})
		app.Add(sleepy).Subscription()
		_, got, _ := do(app.TRPCHandler(), "GET", "/sleepy", "")
		ping := "event: ping\ndata: \n\n"
		check(t, 0, got, 0, "event: connected\ndata: {}\n\n"+ping+ping+"data: 1\n\nevent: return\ndata: \n\n")
	})
}

// ---- schema --------------------------------------------------------------------

func TestSchema(t *testing.T) {
	b, err := newApp(newTodos()).TRPCSchema()
	if err != nil {
		t.Fatal(err)
	}
	t.Log(string(b))
	for _, want := range []string{
		`"todos.create":{"description":"","errors":[{"code":"PAYMENT_REQUIRED","message":"buy more space"},{"code":"GATEWAY_TIMEOUT","message":"the command took too long"},{"code":"UNAUTHORIZED","message":"sign in first"},{"code":"BAD_REQUEST","message":"the input is not valid"},{"code":"INTERNAL_SERVER_ERROR","message":"internal error"}],"input":{"additionalProperties":false,"properties":{"title":{"maxLength":20,"type":"string"}},"required":["title"],"type":"object"},"output":{"$ref":"#/$defs/Todo"},"tracked":true,"type":"mutation"}`,
		`"description":"Lists every todo."`,
	} {
		if !strings.Contains(string(b), want) {
			t.Error("missing:", want)
		}
	}
}
