package errtypes_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"errtypes/appa"
	"errtypes/appb"
	"errtypes/gowuwu"
	"errtypes/todo"
)

type spec map[string]any

func specOf(t *testing.T, app *gowuwu.App) spec {
	t.Helper()
	b, err := app.Spec()
	if err != nil {
		t.Fatal(err)
	}
	var s spec
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func (s spec) responses(path, method string) map[string]any {
	op := s["paths"].(map[string]any)[path].(map[string]any)[strings.ToLower(method)].(map[string]any)
	return op["responses"].(map[string]any)
}

func codes(m map[string]any) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

var apps = map[string]func(limit int) *gowuwu.App{"A": appa.New, "B": appb.New}

func TestSpecAEqualsB(t *testing.T) {
	a, _ := appa.New(500).Spec()
	b, _ := appb.New(500).Spec()
	if !bytes.Equal(a, b) {
		t.Fatalf("A and B produce different specs\n--- A\n%s\n--- B\n%s", a, b)
	}
}

func TestSpecErrors(t *testing.T) {
	want := []struct {
		method, path string
		codes        []string
	}{
		{"GET", "/todos", []string{"200", "400", "500"}},
		{"POST", "/todos", []string{"201", "400", "429", "500"}},
		{"GET", "/todos/{id}", []string{"200", "400", "404", "500"}},
		{"PUT", "/todos/{id}", []string{"200", "400", "404", "500"}},
		{"DELETE", "/todos/{id}", []string{"204", "400", "404", "500"}},
	}
	for name, newApp := range apps {
		s := specOf(t, newApp(500))
		for _, w := range want {
			if got := codes(s.responses(w.path, w.method)); !slices.Equal(got, w.codes) {
				t.Errorf("%s %s %s: responses %v, want %v", name, w.method, w.path, got, w.codes)
			}
		}

		create := s.responses("/todos", "POST")
		if d := create["400"].(map[string]any)["description"]; d != "invalid input; this title is reserved" {
			t.Errorf("%s POST /todos 400 description = %q", name, d)
		}
		tooMany := create["429"].(map[string]any)["content"].(map[string]any)["application/problem+json"].(map[string]any)["schema"].(map[string]any)
		max := tooMany["properties"].(map[string]any)["max"].(map[string]any)
		if max["type"] != "integer" || !slices.Contains(tooMany["required"].([]any), any("max")) {
			t.Errorf("%s POST /todos 429 schema has no required integer max: %v", name, tooMany)
		}
		if !errors.Is(todo.TooMany{Max: 1}, todo.ErrTooMany) {
			t.Errorf("TooMany does not unwrap to ErrTooMany")
		}

		update := s.responses("/todos/{id}", "PUT")
		if d := update["400"].(map[string]any)["description"]; d != "invalid input; this title is reserved" {
			t.Errorf("%s PUT /todos/{id} 400 description = %q", name, d)
		}
	}
}

func TestRuntimeMatchesSpec(t *testing.T) {
	steps := []struct {
		method, url, path, body string
		want                    int
	}{
		{"POST", "/todos", "/todos", `{"title":"Milk"}`, 201},
		{"POST", "/todos", "/todos", `{"title":"Bread"}`, 201},
		{"POST", "/todos", "/todos", `{"title":"Eggs"}`, 429},
		{"POST", "/todos", "/todos", `{"title":"inbox"}`, 400},
		{"POST", "/todos", "/todos", `{"title":""}`, 400},
		{"POST", "/todos", "/todos", `{"title":"x","color":"red"}`, 400},
		{"GET", "/todos", "/todos", ``, 200},
		{"GET", "/todos?done=false", "/todos", ``, 200},
		{"GET", "/todos?done=maybe", "/todos", ``, 400},
		{"GET", "/todos/1", "/todos/{id}", ``, 200},
		{"GET", "/todos/99", "/todos/{id}", ``, 404},
		{"GET", "/todos/abc", "/todos/{id}", ``, 400},
		{"PUT", "/todos/1", "/todos/{id}", `{"title":"Oat milk","done":true}`, 200},
		{"PUT", "/todos/99", "/todos/{id}", `{"title":"x"}`, 404},
		{"PUT", "/todos/1", "/todos/{id}", `{"title":"inbox"}`, 400},
		{"DELETE", "/todos/1", "/todos/{id}", ``, 204},
		{"DELETE", "/todos/1", "/todos/{id}", ``, 404},
	}
	for name, newApp := range apps {
		app := newApp(2)
		s := specOf(t, app)
		srv := httptest.NewServer(app.Handler())
		for _, st := range steps {
			req, _ := http.NewRequest(st.method, srv.URL+st.url, strings.NewReader(st.body))
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(res.Body)
			res.Body.Close()
			code := res.StatusCode
			if code != st.want {
				t.Errorf("%s %s %s: got %d, want %d (%s)", name, st.method, st.url, code, st.want, body)
			}
			if _, ok := s.responses(st.path, st.method)[itoa(code)]; !ok {
				t.Errorf("%s %s %s: status %d is not in the spec", name, st.method, st.url, code)
			}
			if code >= 400 && res.Header.Get("Content-Type") != "application/problem+json" {
				t.Errorf("%s %s %s: content type %q", name, st.method, st.url, res.Header.Get("Content-Type"))
			}
			if code == 429 && !bytes.Contains(body, []byte(`"max":2`)) {
				t.Errorf("%s 429 body has no max: %s", name, body)
			}
		}
		srv.Close()
	}
}

type Ping struct {
	Addr netip.Addr `json:"addr" validate:"required"`
}

var ErrNotIPv4 = gowuwu.NewError(http.StatusUnprocessableEntity, "only IPv4 addresses are supported")

var _ = gowuwu.Errors[netip.Addr](ErrNotIPv4)

type Net struct{}

func (Net) Ping(c *gowuwu.Ctx[Ping]) (string, error) {
	if !c.In.Addr.Is4() {
		return "", ErrNotIPv4
	}
	return "pong", nil
}

type Host struct {
	Name string `json:"name" validate:"required"`
}

func (Net) Resolve(c *gowuwu.Ctx[Host]) (netip.Addr, error) {
	return netip.MustParseAddr("10.0.0.1"), nil
}

func TestForeignTypeWithB(t *testing.T) {
	app := gowuwu.New("net", "1.0.0")
	app.Post("/ping", Net{}.Ping)
	app.Get("/resolve", Net{}.Resolve)
	s := specOf(t, app)
	if got := codes(s.responses("/ping", "POST")); !slices.Equal(got, []string{"200", "400", "422", "500"}) {
		t.Fatalf("responses %v", got)
	}
	if got := codes(s.responses("/resolve", "GET")); !slices.Equal(got, []string{"200", "400", "500"}) {
		t.Fatalf("output types must not add errors, got %v", got)
	}

	srv := httptest.NewServer(app.Handler())
	defer srv.Close()
	for body, want := range map[string]int{`{"addr":"10.0.0.1"}`: 200, `{"addr":"::1"}`: 422, `{"addr":"nope"}`: 400} {
		res, err := http.Post(srv.URL+"/ping", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != want {
			t.Errorf("%s: got %d, want %d", body, res.StatusCode, want)
		}
	}
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}
