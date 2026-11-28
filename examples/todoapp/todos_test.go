package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gowuwu/gowuwu/app"
)

var (
	alice = User{ID: "u1", Org: "acme", Role: "member"}
	bob   = User{ID: "u2", Org: "acme", Role: "member"}
	acme  = Org{ID: "acme", Plan: PlanPro}
)

func testConfig() Config {
	return Config{Addr: ":0", MetricsAddr: ":0", HookSecret: "s3cret", HookOrg: "acme"}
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
	todo, _ := db.Insert(context.Background(), Todo{Org: "tiny", Owner: "u5", Title: "Secret", Status: StatusOpen})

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

	_, err := app.Call(NewTodos(db).Create, CreateTodo{User: alice, Org: free, Title: "One more"})
	if !errors.Is(err, ErrTooMany) {
		t.Fatalf("want TOO_MANY_TODOS, got %v", err)
	}
}

func TestHTTP(t *testing.T) {
	srv := httptest.NewServer(newServer(testConfig(), OpenDB()).Handler())
	defer srv.Close()

	cases := []struct {
		name, method, path, token, body string
		want                            int
	}{
		{"no token", "GET", "/todos", "", "", 401},
		{"no token beats bad body", "POST", "/todos", "", `{`, 401},
		{"viewer can read", "GET", "/todos", "vera-token", "", 200},
		{"viewer cannot write", "POST", "/todos", "vera-token", `{"title":"x"}`, 403},
		{"member creates", "POST", "/todos", "alice-token", `{"title":"Buy milk"}`, 201},
		{"validate tag", "POST", "/todos", "alice-token", `{"title":""}`, 422},
		{"Validate method", "POST", "/todos", "alice-token", `{"title":"inbox"}`, 422},
		{"suspended org", "GET", "/todos", "gus-token", "", 403},
		{"member cannot export", "GET", "/todos/export", "alice-token", "", 403},
		{"admin exports", "GET", "/todos/export", "root-token", "", 200},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest(tc.method, srv.URL+tc.path, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			if tc.token != "" {
				req.Header.Set("Authorization", "Bearer "+tc.token)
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

func TestWebhookSignature(t *testing.T) {
	srv := httptest.NewServer(newServer(testConfig(), OpenDB()).Handler())
	defer srv.Close()

	body := []byte(`{"action":"opened","issue":{"title":"Bug","html_url":"https://github.com/x/y/issues/1"}}`)
	mac := hmac.New(sha256.New, []byte("s3cret"))
	mac.Write(body)

	for sig, want := range map[string]int{
		"sha256=" + hex.EncodeToString(mac.Sum(nil)): 204,
		"sha256=deadbeef": 401,
	} {
		req, _ := http.NewRequest("POST", srv.URL+"/hooks/github", bytes.NewReader(body))
		req.Header.Set("X-GitHub-Event", "issues")
		req.Header.Set("X-Hub-Signature-256", sig)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != want {
			t.Fatalf("sig %s: want %d, got %d", sig, want, res.StatusCode)
		}
	}
}
