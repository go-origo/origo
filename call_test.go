package origo

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/web"
)

type callNotFound struct{ core.NotFound[callNotFound] }

func (callNotFound) Error() string { return "no such todo" }

func callOptions(log *lifeLog) Options[core.App] {
	o := lifeOptions(log, nil)
	o.Config.HTTP = &web.Config{}
	o.Routes = func(a *core.App) {
		a.HTTP("POST /greet").Command(greet)
		a.HTTP("GET /todos/{id}").Command(func(context.Context, struct {
			ID int `json:"id"`
		}) (greetOut, core.Err[callNotFound]) {
			log.add("get")
			return greetOut{}, callNotFound{}
		})
		a.HTTP("GET /count").Stream(func(_ context.Context, in struct {
			N int `json:"n"`
		}, s *core.Stream[int]) core.NoErrors {
			for i := range in.N {
				_ = s.Send(i)
			}
			return nil
		})
	}
	return o
}

func TestBuiltinCommandCall(t *testing.T) {
	log := &lifeLog{}
	_, code, out, errOut := runBuiltin(t, callOptions(log), "command:call", "POST /greet", "--json", `{"name":"Ada"}`)
	if code != 0 || !strings.Contains(out, "Ada") || !strings.HasSuffix(out, "}\n") {
		t.Fatalf("command:call = %d %q %s", code, out, errOut)
	}
	if got := log.get(); !slices.Equal(got, []string{"start lifea", "start lifeb", "stop lifeb", "stop lifea"}) {
		t.Fatalf("modules = %v", got)
	}

	_, code, out, _ = runBuiltin(t, callOptions(&lifeLog{}), "command:call", "POST /greet", "--json", `{"name":"Ada"}`, "--pretty")
	if code != 0 || !strings.Contains(out, "\n  ") {
		t.Fatalf("--pretty = %d %q", code, out)
	}

	file := filepath.Join(t.TempDir(), "in.json")
	if err := os.WriteFile(file, []byte(`{"name":"Bob"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, code, out, _ := runBuiltin(t, callOptions(&lifeLog{}), "command:call", "POST /greet", "--json", "@"+file); code != 0 || !strings.Contains(out, "Bob") {
		t.Fatalf("@file = %d %q", code, out)
	}
	callStdin = strings.NewReader(`{"name":"Cy"}`)
	t.Cleanup(func() { callStdin = os.Stdin })
	if _, code, out, _ := runBuiltin(t, callOptions(&lifeLog{}), "command:call", "POST /greet", "--json", "-"); code != 0 || !strings.Contains(out, "Cy") {
		t.Fatalf("stdin = %d %q", code, out)
	}

	if _, code, out, errOut := runBuiltin(t, callOptions(&lifeLog{}), "command:call", "GET /count", "--json", `{"n":3}`); code != 0 || out != "0\n1\n2\n" {
		t.Fatalf("stream = %d %q %s", code, out, errOut)
	}

	log = &lifeLog{}
	_, code, _, errOut = runBuiltin(t, callOptions(log), "command:call", "GET /todos/{id}", "--json", `{"id":7}`)
	if code != core.ExitCode(callNotFound{}) || !strings.Contains(errOut, "no such todo") || !slices.Contains(log.get(), "get") {
		t.Fatalf("typed failure = %d %s (%v)", code, errOut, log.get())
	}

	invalid := core.ExitCode(core.ChannelError(channel.Key{}, core.CategoryInvalid, "", ""))
	for _, tc := range []struct {
		args []string
		code int
		msg  string
	}{
		{[]string{"command:call", "POST /greet", "--json", `{"nope":1}`}, invalid, "unknown"},
		{[]string{"command:call", "Missing"}, core.ExitCode(callNotFound{}), "no command matches"},
		{[]string{"command:call"}, 2, "takes one command"},
		{[]string{"command:call", "POST /greet", "--json", "@" + filepath.Join(t.TempDir(), "none.json")}, 1, "none.json"},
	} {
		if _, code, _, errOut := runBuiltin(t, callOptions(&lifeLog{}), tc.args...); code != tc.code || !strings.Contains(errOut, tc.msg) {
			t.Errorf("%v = %d (want %d) %s", tc.args, code, tc.code, errOut)
		}
	}
}
