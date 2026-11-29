package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gowuwu/gowuwu/app"
)

var (
	alice = User{ID: "u1", Org: "acme", Role: "member"}
	bob   = User{ID: "u2", Org: "acme", Role: "member"}
	root  = User{ID: "u4", Org: "acme", Role: "admin"}
	tina  = User{ID: "u5", Org: "tiny", Role: "member"}
)

func testConfig() Config {
	return Config{
		Addr:        ":0",
		MetricsAddr: ":0",
		MCPSecret:   "test-mcp-secret",
		HookSecret:  "s3cret",
		HookOrg:     "acme",
	}
}

func newTestServer(t *testing.T, cfg Config, db *DB) *httptest.Server {
	t.Helper()
	b, err := newServer(cfg, db).Build()
	if err != nil {
		t.Fatalf("build server: %v", err)
	}
	srv := httptest.NewServer(b.Handler())
	t.Cleanup(srv.Close)
	return srv
}

func TestUpdateNotOwner(t *testing.T) {
	db := OpenDB()
	todo, _ := db.Insert(context.Background(), Todo{Org: "acme", Owner: alice.ID, Title: "Buy milk", Status: StatusOpen})

	title := "Mine now"
	_, err := app.Call(NewTodos(db).Update, UpdateTodo{User: bob, ID: todo.ID, Title: &title})
	if !errors.Is(err, ErrNotTheOwner) {
		t.Fatalf("want NOT_THE_OWNER, got %v", err)
	}
}

func TestOtherOrgIsNotFound(t *testing.T) {
	db := OpenDB()
	todo, _ := db.Insert(context.Background(), Todo{Org: "tiny", Owner: tina.ID, Title: "Secret", Status: StatusOpen})

	_, err := app.Call(NewTodos(db).Get, GetTodo{User: alice, ID: todo.ID})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("want TODO_NOT_FOUND, got %v", err)
	}
}

func TestCreateOverQuota(t *testing.T) {
	db := OpenDB()
	free := Org{ID: "tiny", Plan: PlanFree}
	for range PlanFree.MaxTodos() {
		db.Insert(context.Background(), Todo{Org: "tiny", Status: StatusOpen})
	}

	_, err := app.Call(NewTodos(db).Create, CreateTodo{User: tina, Org: free, Title: "One more"})
	if !errors.Is(err, ErrTooMany) {
		t.Fatalf("want TOO_MANY_TODOS, got %v", err)
	}
}

func TestDeleteVoidAndExportStream(t *testing.T) {
	db := OpenDB()
	t1, _ := db.Insert(context.Background(), Todo{Org: "acme", Owner: alice.ID, Title: "First", Status: StatusOpen})
	t2, _ := db.Insert(context.Background(), Todo{Org: "acme", Owner: alice.ID, Title: "Second", Status: StatusOpen})

	if err := app.CallVoid(NewTodos(db).Delete, DeleteTodo{User: root, ID: t1.ID}); err != nil {
		t.Fatalf("admin delete: %v", err)
	}

	var got []Todo
	for todo, err := range app.CallStream(NewTodos(db).Export, ExportTodos{User: root}) {
		if err != nil {
			t.Fatalf("export stream: %v", err)
		}
		got = append(got, todo)
	}
	if len(got) != 1 || got[0].ID != t2.ID {
		t.Fatalf("want [%s], got %+v", t2.ID, got)
	}
}

func TestHTTP(t *testing.T) {
	db := OpenDB()
	seed, _ := db.Insert(context.Background(), Todo{Org: "acme", Owner: alice.ID, Title: "Seed", Note: "initial", Status: StatusOpen})
	srv := newTestServer(t, testConfig(), db)

	cases := []struct {
		name, method, path, token, contentType, body string
		want                                         int
	}{
		{"no token", "GET", "/todos", "", "application/json", "", 401},
		{"no token beats bad body", "POST", "/todos", "", "application/json", `{`, 401},
		{"viewer can read", "GET", "/todos", "vera-token", "application/json", "", 200},
		{"viewer cannot write", "POST", "/todos", "vera-token", "application/json", `{"title":"x"}`, 403},
		{"member creates", "POST", "/todos", "alice-token", "application/json", `{"title":"Buy milk"}`, 201},
		{"validate tag", "POST", "/todos", "alice-token", "application/json", `{"title":""}`, 422},
		{"Validate method", "POST", "/todos", "alice-token", "application/json", `{"title":"inbox"}`, 422},
		{"patch empty title rejected", "PATCH", "/todos/" + seed.ID, "alice-token", "application/json", `{"title":""}`, 422},
		{"patch null on pointer rejected", "PATCH", "/todos/" + seed.ID, "alice-token", "application/json", `{"title":null}`, 422},
		{"patch inbox title rejected", "PATCH", "/todos/" + seed.ID, "alice-token", "application/json", `{"title":"inbox"}`, 422},
		{"patch null clears nullable note", "PATCH", "/todos/" + seed.ID, "alice-token", "application/json", `{"note":null}`, 200},
		{"not found returns 404", "GET", "/todos/missing", "alice-token", "application/json", "", 404},
		{"suspended org", "GET", "/todos", "gus-token", "application/json", "", 403},
		{"member cannot export", "GET", "/todos/export", "alice-token", "application/json", "", 403},
		{"admin exports ndjson", "GET", "/todos/export", "root-token", "application/json", "", 200},
		{"admin imports csv", "POST", "/todos/import", "root-token", "text/csv", "From CSV\n", 200},
		{"bad csv rejects atomically", "POST", "/todos/import", "root-token", "text/csv", "Good row\ninbox\n", 422},
		{"owner deletes", "DELETE", "/todos/" + seed.ID, "alice-token", "application/json", "", 204},
	}

	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest(tc.method, srv.URL+tc.path, strings.NewReader(tc.body))
			if tc.body != "" {
				req.Header.Set("Content-Type", tc.contentType)
			}
			if tc.token != "" {
				req.Header.Set("Authorization", "Bearer "+tc.token)
			}
			res, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			if res.StatusCode != tc.want {
				t.Fatalf("want %d, got %d", tc.want, res.StatusCode)
			}
			if tc.name == "admin exports ndjson" {
				if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/x-ndjson") {
					t.Fatalf("want application/x-ndjson, got %q", ct)
				}
			}
			if tc.name == "not found returns 404" {
				if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/problem+json") {
					t.Fatalf("want application/problem+json, got %q", ct)
				}
				var p struct {
					Code string `json:"code"`
				}
				if err := json.NewDecoder(res.Body).Decode(&p); err != nil || p.Code != "TODO_NOT_FOUND" {
					t.Fatalf("want TODO_NOT_FOUND problem, got %+v (err=%v)", p, err)
				}
			}
		})
	}

	t.Run("quick add form redirects", func(t *testing.T) {
		form := url.Values{"title": {"From form"}}
		req, _ := http.NewRequest("POST", srv.URL+"/todos/quick", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Authorization", "Bearer alice-token")
		req.AddCookie(&http.Cookie{Name: "tz", Value: "UTC"})
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusSeeOther {
			t.Fatalf("want 303, got %d", res.StatusCode)
		}
		if loc := res.Header.Get("Location"); !strings.HasPrefix(loc, "/todos/t") {
			t.Fatalf("want /todos/t... redirect, got %q", loc)
		}
	})

	t.Run("status module route serves version", func(t *testing.T) {
		res, err := client.Get(srv.URL + "/status")
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("want 200, got %d", res.StatusCode)
		}
	})
}

func TestWebhookSignature(t *testing.T) {
	srv := newTestServer(t, testConfig(), OpenDB())

	validBody := []byte(`{"action":"opened","issue":{"title":"Bug","html_url":"https://github.com/x/y/issues/1"}}`)
	badJSON := []byte(`{not-json`)

	sign := func(body []byte) string {
		mac := hmac.New(sha256.New, []byte("s3cret"))
		mac.Write(body)
		return "sha256=" + hex.EncodeToString(mac.Sum(nil))
	}

	cases := []struct {
		name string
		body []byte
		sig  string
		want int
	}{
		{"valid signature", validBody, sign(validBody), 204},
		{"wrong signature", validBody, "sha256=deadbeef", 401},
		{"missing signature", validBody, "", 401},
		{"malformed json", badJSON, sign(badJSON), 422},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest("POST", srv.URL+"/hooks/github", bytes.NewReader(tc.body))
			req.Header.Set("X-GitHub-Event", "issues")
			if tc.sig != "" {
				req.Header.Set("X-Hub-Signature-256", tc.sig)
			}
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != tc.want {
				t.Fatalf("want %d, got %d", tc.want, res.StatusCode)
			}
		})
	}
}
