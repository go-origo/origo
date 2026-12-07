package cli_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
)

// Custom CLI output formatting tests verify that:
//   - types implementing CLIFormat(io.Writer) error bypass JSON output via value or pointer receivers,
//   - result:"*" wrappers check the unwrapped result first and fall back to the wrapper itself,
//   - typed nil pointer outputs fall back to JSON "null" rather than invoking CLIFormat on nil,
//   - errors returned by CLIFormat propagate to Exec callers.

type valueFormattedOut struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

func (o valueFormattedOut) CLIFormat(w io.Writer) error {
	_, err := fmt.Fprintf(w, "%s=%d\n", o.Name, o.Count)
	return err
}

type ptrFormattedOut struct {
	Items []string `json:"items"`
}

func (o *ptrFormattedOut) CLIFormat(w io.Writer) error {
	_, err := fmt.Fprintf(w, "items:%s\n", strings.Join(o.Items, ","))
	return err
}

type wrappedInnerFormatted struct {
	Status int               `http:"status=200"`
	Body   valueFormattedOut `result:"*"`
}

type wrappedOuterFormatted struct {
	ContentType string `http:"header=Content-Type"`
	Body        string `result:"*"`
}

func (o wrappedOuterFormatted) CLIFormat(w io.Writer) error {
	_, err := fmt.Fprintf(w, "[%s] %s", o.ContentType, o.Body)
	return err
}

type failFormatOut struct{}

var errFormatFailed = errors.New("write failed")

func (failFormatOut) CLIFormat(io.Writer) error { return errFormatFailed }

type jsonOnlyOut struct {
	Name string `json:"name"`
}

type headerOnlyFormattedOut struct {
	Status int `http:"status=204"`
}

func (headerOnlyFormattedOut) CLIFormat(w io.Writer) error {
	_, err := io.WriteString(w, "deleted\n")
	return err
}

func TestCLIFormat(t *testing.T) {
	t.Run("value receiver", func(t *testing.T) {
		out := &bytes.Buffer{}
		app := core.New(core.App{}, cli.New(cli.Config{Out: out}))
		app.CLI("report value").Command(func(context.Context, core.NoInput) (valueFormattedOut, core.NoErrors) {
			return valueFormattedOut{Name: "open", Count: 3}, nil
		})
		if err := app.Exec(t.Context(), "report", "value"); err != nil {
			t.Fatalf("Exec = %v", err)
		}
		if got := out.String(); got != "open=3\n" {
			t.Fatalf("out = %q, want %q", got, "open=3\n")
		}
	})

	t.Run("pointer receiver on value return", func(t *testing.T) {
		out := &bytes.Buffer{}
		app := core.New(core.App{}, cli.New(cli.Config{Out: out}))
		app.CLI("report ptr").Command(func(context.Context, core.NoInput) (ptrFormattedOut, core.NoErrors) {
			return ptrFormattedOut{Items: []string{"a", "b"}}, nil
		})
		if err := app.Exec(t.Context(), "report", "ptr"); err != nil {
			t.Fatalf("Exec = %v", err)
		}
		if got := out.String(); got != "items:a,b\n" {
			t.Fatalf("out = %q, want %q", got, "items:a,b\n")
		}
	})

	t.Run("pointer receiver on pointer return and nil pointer fallback", func(t *testing.T) {
		out := &bytes.Buffer{}
		app := core.New(core.App{}, cli.New(cli.Config{Out: out}))
		app.CLI("report nonnil").Command(func(context.Context, core.NoInput) (*ptrFormattedOut, core.NoErrors) {
			return &ptrFormattedOut{Items: []string{"x"}}, nil
		})
		app.CLI("report nil").Command(func(context.Context, core.NoInput) (*ptrFormattedOut, core.NoErrors) {
			return nil, nil
		})
		if err := app.Exec(t.Context(), "report", "nonnil"); err != nil {
			t.Fatalf("Exec nonnil = %v", err)
		}
		if got := out.String(); got != "items:x\n" {
			t.Fatalf("nonnil out = %q, want %q", got, "items:x\n")
		}
		out.Reset()
		if err := app.Exec(t.Context(), "report", "nil"); err != nil {
			t.Fatalf("Exec nil = %v", err)
		}
		if got := strings.TrimSpace(out.String()); got != "null" {
			t.Fatalf("nil out = %q, want %q", got, "null")
		}
	})

	t.Run("result wrapper inner and outer formatters", func(t *testing.T) {
		out := &bytes.Buffer{}
		app := core.New(core.App{}, cli.New(cli.Config{Out: out}))
		app.CLI("wrap inner").Command(func(context.Context, core.NoInput) (wrappedInnerFormatted, core.NoErrors) {
			return wrappedInnerFormatted{Status: 200, Body: valueFormattedOut{Name: "done", Count: 7}}, nil
		})
		app.CLI("wrap outer").Command(func(context.Context, core.NoInput) (wrappedOuterFormatted, core.NoErrors) {
			return wrappedOuterFormatted{ContentType: "text/plain", Body: "ok\n"}, nil
		})
		if err := app.Exec(t.Context(), "wrap", "inner"); err != nil {
			t.Fatalf("Exec inner = %v", err)
		}
		if got := out.String(); got != "done=7\n" {
			t.Fatalf("inner out = %q, want %q", got, "done=7\n")
		}
		out.Reset()
		if err := app.Exec(t.Context(), "wrap", "outer"); err != nil {
			t.Fatalf("Exec outer = %v", err)
		}
		if got := out.String(); got != "[text/plain] ok\n" {
			t.Fatalf("outer out = %q, want %q", got, "[text/plain] ok\n")
		}
	})

	t.Run("json default when CLIFormat not implemented", func(t *testing.T) {
		out := &bytes.Buffer{}
		app := core.New(core.App{}, cli.New(cli.Config{Out: out}))
		app.CLI("report json").Command(func(context.Context, core.NoInput) (jsonOnlyOut, core.NoErrors) {
			return jsonOnlyOut{Name: "plain"}, nil
		})
		if err := app.Exec(t.Context(), "report", "json"); err != nil {
			t.Fatalf("Exec = %v", err)
		}
		if !strings.Contains(out.String(), `"name": "plain"`) {
			t.Fatalf("out = %q, want JSON output", out.String())
		}
	})

	t.Run("formatter error propagates", func(t *testing.T) {
		app := core.New(core.App{}, cli.New(cli.Config{Out: &bytes.Buffer{}}))
		app.CLI("report fail").Command(func(context.Context, core.NoInput) (failFormatOut, core.NoErrors) {
			return failFormatOut{}, nil
		})
		err := app.Exec(t.Context(), "report", "fail")
		if !errors.Is(err, errFormatFailed) {
			t.Fatalf("err = %v, want %v", err, errFormatFailed)
		}
	})

	t.Run("header-only output with CLIFormat", func(t *testing.T) {
		out := &bytes.Buffer{}
		app := core.New(core.App{}, cli.New(cli.Config{Out: out}))
		app.CLI("report status").Command(func(context.Context, core.NoInput) (headerOnlyFormattedOut, core.NoErrors) {
			return headerOnlyFormattedOut{Status: 204}, nil
		})
		if err := app.Exec(t.Context(), "report", "status"); err != nil {
			t.Fatalf("Exec = %v", err)
		}
		if got := out.String(); got != "deleted\n" {
			t.Fatalf("out = %q, want %q", got, "deleted\n")
		}
	})
}

type deleteItemIn struct {
	Target string `json:"target" validate:"required"`
	Force  bool   `json:"force"`
}

func (in deleteItemIn) CLIConfirm(context.Context) string {
	if in.Force {
		return ""
	}
	return "Delete " + in.Target + "?"
}

type ptrConfirmIn struct {
	Name string `json:"name" validate:"required"`
}

func (in *ptrConfirmIn) CLIConfirm(context.Context) string {
	return "Purge " + in.Name + "? "
}

func TestCLIConfirmDynamic(t *testing.T) {
	for _, tc := range []struct {
		name       string
		in         string
		cfgYes     bool
		args       []string
		wantRan    bool
		wantExit   int
		wantErr    string
		wantPrompt string
	}{
		{
			name:       "lowercase y",
			in:         "y\n",
			args:       []string{"item", "delete", "prod-db"},
			wantRan:    true,
			wantPrompt: "Delete prod-db? [y/N]: ",
		},
		{
			name:       "uppercase YES without trailing newline",
			in:         "YES",
			args:       []string{"item", "delete", "prod-db"},
			wantRan:    true,
			wantPrompt: "Delete prod-db? [y/N]: ",
		},
		{
			name:       "declined with n",
			in:         "n\n",
			args:       []string{"item", "delete", "prod-db"},
			wantRan:    false,
			wantExit:   2,
			wantErr:    "command aborted",
			wantPrompt: "Delete prod-db? [y/N]: ",
		},
		{
			name:       "empty input EOF",
			in:         "",
			args:       []string{"item", "delete", "prod-db"},
			wantRan:    false,
			wantExit:   2,
			wantErr:    "command aborted",
			wantPrompt: "Delete prod-db? [y/N]: ",
		},
		{
			name:       "newline only uses default N",
			in:         "\n",
			args:       []string{"item", "delete", "prod-db"},
			wantRan:    false,
			wantExit:   2,
			wantErr:    "command aborted",
			wantPrompt: "Delete prod-db? [y/N]: ",
		},
		{
			name:       "flag --yes skips prompt",
			in:         "",
			args:       []string{"item", "delete", "prod-db", "--yes"},
			wantRan:    true,
			wantPrompt: "",
		},
		{
			name:       "Config.Yes skips prompt",
			in:         "",
			cfgYes:     true,
			args:       []string{"item", "delete", "prod-db"},
			wantRan:    true,
			wantPrompt: "",
		},
		{
			name:       "--yes=false still prompts",
			in:         "n\n",
			args:       []string{"item", "delete", "prod-db", "--yes=false"},
			wantRan:    false,
			wantExit:   2,
			wantErr:    "command aborted",
			wantPrompt: "Delete prod-db? [y/N]: ",
		},
		{
			name:       "empty dynamic CLIConfirm skips prompt",
			in:         "",
			args:       []string{"item", "delete", "prod-db", "--force"},
			wantRan:    true,
			wantPrompt: "",
		},
		{
			name:       "pointer receiver prompt gets the uniform suffix",
			in:         "yes\n",
			args:       []string{"item", "purge", "cache"},
			wantRan:    true,
			wantPrompt: "Purge cache? [y/N]: ",
		},
		{
			name:       "--yes=false overrides Config.Yes",
			in:         "n\n",
			cfgYes:     true,
			args:       []string{"item", "delete", "prod-db", "--yes=false"},
			wantRan:    false,
			wantExit:   2,
			wantErr:    "command aborted",
			wantPrompt: "Delete prod-db? [y/N]: ",
		},
		{
			name:       "escape sequences stripped from prompt",
			in:         "y\n",
			args:       []string{"item", "delete", "prod\x1b]0;pwned\a\x1b[2J-db"},
			wantRan:    true,
			wantPrompt: "Delete prod-db? [y/N]: ",
		},
		{
			name:       "input past 1 KiB is not read",
			in:         strings.Repeat("y", 2048) + "\n",
			args:       []string{"item", "delete", "prod-db"},
			wantRan:    false,
			wantExit:   2,
			wantErr:    "command aborted",
			wantPrompt: "Delete prod-db? [y/N]: ",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := &bytes.Buffer{}
			errOut := &bytes.Buffer{}
			ran := false
			app := core.New(core.App{}, cli.New(cli.Config{
				In:  strings.NewReader(tc.in),
				Out: out,
				Err: errOut,
				Yes: tc.cfgYes,
			}))
			app.CLI("item delete").Command(func(_ context.Context, in deleteItemIn) (string, core.NoErrors) {
				ran = true
				return in.Target, nil
			})
			app.CLI("item purge").Command(func(_ context.Context, in ptrConfirmIn) (string, core.NoErrors) {
				ran = true
				return in.Name, nil
			})

			err := app.Exec(t.Context(), tc.args...)
			if ran != tc.wantRan {
				t.Fatalf("ran = %v, want %v (err=%v)", ran, tc.wantRan, err)
			}
			if got := core.ExitCode(err); got != tc.wantExit {
				t.Fatalf("ExitCode = %d, want %d (err=%v)", got, tc.wantExit, err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("err = %v, want substring %q", err, tc.wantErr)
			}
			if got := errOut.String(); got != tc.wantPrompt {
				t.Fatalf("errOut = %q, want %q", got, tc.wantPrompt)
			}
		})
	}
}

func TestCLIConfirmRunsAfterValidationAndAuth(t *testing.T) {
	t.Run("invalid input fails before prompt", func(t *testing.T) {
		errOut := &bytes.Buffer{}
		app := core.New(core.App{}, cli.New(cli.Config{
			In:  strings.NewReader("y\n"),
			Out: &bytes.Buffer{},
			Err: errOut,
		}))
		app.CLI("item delete").Command(func(_ context.Context, in deleteItemIn) (string, core.NoErrors) {
			return in.Target, nil
		})
		err := app.Exec(t.Context(), "item", "delete")
		if core.ExitCode(err) != 2 {
			t.Fatalf("ExitCode = %d, want 2 (err=%v)", core.ExitCode(err), err)
		}
		if errOut.Len() != 0 {
			t.Fatalf("expected no prompt on validation failure, got %q", errOut.String())
		}
	})

	t.Run("auth error fails before prompt", func(t *testing.T) {
		errOut := &bytes.Buffer{}
		ran := false
		app := core.New(core.App{}, cli.New(cli.Config{
			In:  strings.NewReader("y\n"),
			Out: &bytes.Buffer{},
			Err: errOut,
		}))
		app.With(func(ctx context.Context, _ core.NoInput, _ core.Next) core.Err[authFail] {
			return authFail{}
		}).CLI("item delete").Command(func(_ context.Context, in deleteItemIn) (string, core.NoErrors) {
			ran = true
			return in.Target, nil
		})
		err := app.Exec(t.Context(), "item", "delete", "prod-db")
		if core.ExitCode(err) != 3 {
			t.Fatalf("ExitCode = %d, want 3 (err=%v)", core.ExitCode(err), err)
		}
		if ran {
			t.Fatal("command ran despite auth error")
		}
		if errOut.Len() != 0 {
			t.Fatalf("expected no prompt on auth error, got %q", errOut.String())
		}
	})
}

func TestCLIConfirmStaticNoInputAndBranch(t *testing.T) {
	runCase := func(t *testing.T, stdin string, args ...string) (ran bool, prompt string, err error) {
		t.Helper()
		errOut := &bytes.Buffer{}
		app := core.New(core.App{}, cli.New(cli.Config{
			In:  strings.NewReader(stdin),
			Out: &bytes.Buffer{},
			Err: errOut,
		}))
		app.CLI("db reset").Set(cli.Confirm, "Reset the entire database?").
			Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
				ran = true
				return core.NoOutput{}, nil
			})
		danger := app.CLI("danger").Set(cli.Confirm, "Proceed with dangerous action?").Branch()
		danger.CLI("nuke").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
			ran = true
			return core.NoOutput{}, nil
		})
		danger.CLI("safe").Set(cli.Confirm, "").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
			ran = true
			return core.NoOutput{}, nil
		})
		err = app.Exec(t.Context(), args...)
		return ran, errOut.String(), err
	}

	ran, prompt, err := runCase(t, "n\n", "db", "reset")
	if ran || core.ExitCode(err) != 2 || prompt != "Reset the entire database? [y/N]: " {
		t.Fatalf("declined = (ran=%v, prompt=%q, err=%v)", ran, prompt, err)
	}
	if pub, ok := errors.AsType[*core.Error](err); !ok || pub.Code != "aborted" {
		t.Fatalf("declined error = %#v, want aborted", err)
	}

	ran, prompt, err = runCase(t, "y\n", "db", "reset")
	if !ran || err != nil || prompt != "Reset the entire database? [y/N]: " {
		t.Fatalf("confirmed = (ran=%v, prompt=%q, err=%v)", ran, prompt, err)
	}

	ran, prompt, err = runCase(t, "", "db", "reset", "--yes")
	if !ran || err != nil || prompt != "" {
		t.Fatalf("--yes = (ran=%v, prompt=%q, err=%v)", ran, prompt, err)
	}

	ran, prompt, err = runCase(t, "yes\n", "danger", "nuke")
	if !ran || err != nil || prompt != "Proceed with dangerous action? [y/N]: " {
		t.Fatalf("branch = (ran=%v, prompt=%q, err=%v)", ran, prompt, err)
	}

	ran, prompt, err = runCase(t, "", "danger", "safe")
	if !ran || err != nil || prompt != "" {
		t.Fatalf("branch override empty = (ran=%v, prompt=%q, err=%v)", ran, prompt, err)
	}
}

func TestCLIYesFlagParsingAndHelp(t *testing.T) {
	t.Run("help displays [--yes] and respects --yes --help", func(t *testing.T) {
		out := &bytes.Buffer{}
		ran := false
		app := core.New(core.App{}, cli.New(cli.Config{
			In:  strings.NewReader(""),
			Out: out,
			Err: &bytes.Buffer{},
		}))
		app.CLI("db reset").Doc(core.Doc{Summary: "Reset database"}).
			Set(cli.Confirm, "Reset?").
			Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
				ran = true
				return core.NoOutput{}, nil
			})
		app.CLI("item delete").Doc(core.Doc{Summary: "Delete item"}).
			Command(func(_ context.Context, in deleteItemIn) (string, core.NoErrors) {
				ran = true
				return in.Target, nil
			})

		if err := app.Exec(t.Context(), "db", "reset", "--help"); err != nil {
			t.Fatalf("--help = %v", err)
		}
		if !strings.Contains(out.String(), "db reset [--yes]") {
			t.Fatalf("usage missing [--yes]:\n%s", out.String())
		}

		out.Reset()
		if err := app.Exec(t.Context(), "item", "delete", "--yes", "--help"); err != nil {
			t.Fatalf("--yes --help = %v", err)
		}
		if ran || !strings.Contains(out.String(), "item delete --target ... [--force] [--yes]") {
			t.Fatalf("ran=%v, usage:\n%s", ran, out.String())
		}
	})

	t.Run("positional args never bind --yes and bad --yes errors cleanly", func(t *testing.T) {
		app := core.New(core.App{}, cli.New(cli.Config{
			In:  strings.NewReader("y\n"),
			Out: &bytes.Buffer{},
			Err: &bytes.Buffer{},
		}))
		app.CLI("db reset").Set(cli.Confirm, "Reset?").
			Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
				return core.NoOutput{}, nil
			})

		err := app.Exec(t.Context(), "db", "reset", "extra")
		if core.ExitCode(err) != 2 || !strings.Contains(err.Error(), `unexpected argument "extra"`) {
			t.Fatalf("unexpected positional err = %v", err)
		}

		err = app.Exec(t.Context(), "db", "reset", "--yes=maybe")
		if core.ExitCode(err) != 2 || !strings.Contains(err.Error(), "--yes must be true or false") {
			t.Fatalf("bad --yes value err = %v", err)
		}

		err = app.Exec(t.Context(), "db", "reset", "--yes", "--yes")
		if core.ExitCode(err) != 2 || !strings.Contains(err.Error(), "--yes specified more than once") {
			t.Fatalf("duplicate --yes err = %v", err)
		}

		app2 := core.New(core.App{}, cli.New(cli.Config{
			In:  strings.NewReader("y\n"),
			Out: &bytes.Buffer{},
			Err: &bytes.Buffer{},
		}))
		app2.CLI("item delete").Command(func(_ context.Context, in deleteItemIn) (string, core.NoErrors) {
			return in.Target, nil
		})
		err = app2.Exec(t.Context(), "item", "delete", "prod-db", "true", "unexpected")
		if core.ExitCode(err) != 2 || !strings.Contains(err.Error(), `unexpected argument "unexpected"`) {
			t.Fatalf("positional bound --yes unexpectedly: err = %v", err)
		}
	})
}

type yesJSONCollisionIn struct {
	Target string `json:"target"`
	Yes    bool   `json:"yes"`
}

func (yesJSONCollisionIn) CLIConfirm(context.Context) string { return "Confirm?" }

type yesFlagCollisionIn struct {
	Target string `json:"target"`
	Force  bool   `cli:"flag=yes"`
}

func (yesFlagCollisionIn) CLIConfirm(context.Context) string { return "Confirm?" }

type yesMiddlewareIn struct {
	Yes bool `json:"yes"`
}

func TestCLIYesCollisionRejectedAtBuild(t *testing.T) {
	for _, tc := range []struct {
		name string
		reg  func(*core.App)
	}{
		{
			name: "json yes with dynamic CLIConfirm",
			reg: func(a *core.App) {
				a.CLI("boom").Command(func(context.Context, yesJSONCollisionIn) (core.NoOutput, core.NoErrors) {
					return core.NoOutput{}, nil
				})
			},
		},
		{
			name: "cli flag=yes with dynamic CLIConfirm",
			reg: func(a *core.App) {
				a.CLI("boom").Command(func(context.Context, yesFlagCollisionIn) (core.NoOutput, core.NoErrors) {
					return core.NoOutput{}, nil
				})
			},
		},
		{
			name: "json yes with static cli.Confirm",
			reg: func(a *core.App) {
				a.CLI("boom").Set(cli.Confirm, "Confirm?").
					Command(func(_ context.Context, _ struct {
						Yes bool `json:"yes"`
					}) (core.NoOutput, core.NoErrors) {
						return core.NoOutput{}, nil
					})
			},
		},
		{
			name: "middleware json yes with confirming command",
			reg: func(a *core.App) {
				a.With(func(ctx context.Context, _ yesMiddlewareIn, next core.Next) core.NoErrors {
					return next(ctx)
				}).CLI("boom").Set(cli.Confirm, "Confirm?").
					Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
						return core.NoOutput{}, nil
					})
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := core.New(core.App{}, cli.New(cli.Config{Out: &bytes.Buffer{}}))
			tc.reg(app)
			err := app.Build()
			if err == nil || !strings.Contains(err.Error(), "the flag --yes has two meanings, or is reserved") {
				t.Fatalf("Build err = %v, want --yes collision error", err)
			}
		})
	}

	t.Run("non-string cli.Confirm rejected at Build", func(t *testing.T) {
		app := core.New(core.App{}, cli.New(cli.Config{Out: &bytes.Buffer{}}))
		app.CLI("bad").Set(cli.Confirm, 42).
			Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
				return core.NoOutput{}, nil
			})
		err := app.Build()
		if err == nil || !strings.Contains(err.Error(), "cli.Confirm requires a string prompt") {
			t.Fatalf("Build err = %v, want non-string cli.Confirm error", err)
		}
	})

	t.Run("json yes allowed when command does not confirm", func(t *testing.T) {
		out := &bytes.Buffer{}
		app := core.New(core.App{}, cli.New(cli.Config{Out: out}))
		app.CLI("ok").Command(func(_ context.Context, in struct {
			Yes bool `json:"yes"`
		}) (bool, core.NoErrors) {
			return in.Yes, nil
		})
		if err := app.Exec(t.Context(), "ok", "--yes"); err != nil {
			t.Fatalf("Exec = %v", err)
		}
		if strings.TrimSpace(out.String()) != "true" {
			t.Fatalf("out = %q, want true", out.String())
		}
	})
}

func TestCLIConfirmHonorsContext(t *testing.T) {
	pr, pw := io.Pipe()
	defer pw.Close()
	errOut := &bytes.Buffer{}
	ran := false
	app := core.New(core.App{}, cli.New(cli.Config{In: pr, Out: &bytes.Buffer{}, Err: errOut}))
	app.CLI("db reset").Set(cli.Confirm, "Reset?").
		Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
			ran = true
			return core.NoOutput{}, nil
		})
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(20*time.Millisecond, cancel)
	err := app.Exec(ctx, "db", "reset")
	if e, ok := errors.AsType[*core.Error](err); ran || !ok || e.Code != "aborted" {
		t.Fatalf("ran=%v err=%v, want aborted when canceled while waiting for stdin", ran, err)
	}
	if errOut.String() != "Reset? [y/N]: " {
		t.Fatalf("prompt = %q", errOut.String())
	}
}
