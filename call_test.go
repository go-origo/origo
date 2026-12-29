package origo

import (
	"context"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/term"
	"github.com/go-origo/origo/web"
)

type callNotFound struct{ core.NotFound[callNotFound] }

func (callNotFound) Error() string { return "no such todo" }

type callLogin struct {
	Session string   `http:"header=X-Session"`
	Body    greetOut `result:"*"`
}

func callOptions(log *lifeLog) Options[core.App] {
	o := lifeOptions(log, nil)
	o.Channels = append(o.Channels, web.New(web.Config{}))
	o.Channels = append(o.Channels, cli.New(cli.Config{Out: io.Discard}))
	o.Register = func(a *core.App) {
		a.HTTP("POST /greet").Command(greet)
		a.HTTP("GET /todos/{id}").Command(func(context.Context, struct {
			ID int `json:"id"`
		}) (greetOut, core.Err[callNotFound]) {
			log.add("get")
			return greetOut{}, callNotFound{}
		})
		a.CLI("purge", cli.Confirm("Delete everything?")).Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
			log.add("purge")
			return core.NoOutput{}, nil
		})
		a.HTTP("POST /login").Command(func(context.Context, core.NoInput) (callLogin, core.NoErrors) {
			return callLogin{Session: "secret-token", Body: greetOut{Message: "hi"}}, nil
		})
		a.HTTP("GET /nan").Stream(func(_ context.Context, _ core.NoInput, s *core.Stream[float64]) core.NoErrors {
			_ = s.Send(1)
			_ = s.Send(math.NaN())
			_ = s.Send(2)
			return nil
		})
		a.HTTP("GET /evil").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
			return core.NoOutput{}, errors.New("bad \x1b]0;owned\x07title")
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

	// The result alone: the header stays out.
	if _, code, out, errOut := runBuiltin(t, callOptions(&lifeLog{}), "command:call", "POST /login"); code != 0 || out != "{\"message\":\"hi\"}\n" {
		t.Errorf("output = %d %q %s", code, out, errOut)
	}
	// A stream item that can't be JSON fails the call.
	if _, code, out, errOut := runBuiltin(t, callOptions(&lifeLog{}), "command:call", "GET /nan"); code == 0 || out != "1\n" || !strings.Contains(errOut, "can't be JSON") {
		t.Errorf("NaN stream = %d %q %s", code, out, errOut)
	}
	// A command's error never reaches the terminal with its escapes.
	if _, code, _, errOut := runBuiltin(t, callOptions(&lifeLog{}), "command:call", "GET /evil"); code == 0 || strings.ContainsRune(errOut, 0x1b) {
		t.Errorf("escapes = %d %q", code, errOut)
	}
}

func TestBuiltinCommandCallConfirm(t *testing.T) {
	terminal := false
	callIsTerminal = func() bool { return terminal }
	t.Cleanup(func() {
		callIsTerminal = func() bool { f, ok := callStdin.(*os.File); return ok && term.IsTTY(f) }
		callStdin = os.Stdin
	})
	run := func(stdin string, args ...string) (int, string, []string) {
		t.Helper()
		callStdin = strings.NewReader(stdin)
		log := &lifeLog{}
		_, code, _, errOut := runBuiltin(t, callOptions(log), append([]string{"command:call", "purge"}, args...)...)
		return code, errOut, log.get()
	}
	invalid := core.ExitCode(core.ChannelError(channel.Key{}, core.CategoryInvalid, "", ""))
	if code, errOut, log := run(""); code != invalid || !strings.Contains(errOut, "Delete everything?: pass --yes") || slices.Contains(log, "purge") {
		t.Errorf("no terminal = %d %s %v", code, errOut, log)
	}
	if code, _, log := run("", "--yes"); code != 0 || !slices.Contains(log, "purge") {
		t.Errorf("--yes = %d %v", code, log)
	}
	terminal = true
	if code, errOut, log := run("y\n"); code != 0 || !strings.Contains(errOut, "Delete everything? [y/N]: ") || !slices.Contains(log, "purge") {
		t.Errorf("answered y = %d %s %v", code, errOut, log)
	}
	if code, errOut, log := run("n\n"); code != invalid || !strings.Contains(errOut, "aborted") || slices.Contains(log, "purge") {
		t.Errorf("answered n = %d %s %v", code, errOut, log)
	}
	// The input on stdin leaves nothing to answer with.
	if code, errOut, log := run("{}", "--json", "-"); code != invalid || !strings.Contains(errOut, "pass --yes") || slices.Contains(log, "purge") {
		t.Errorf("stdin input = %d %s %v", code, errOut, log)
	}
}
