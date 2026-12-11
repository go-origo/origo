package cli_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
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
		app := core.New(channel.Key{}, core.App{}, cli.New(cli.Config{Out: out}))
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
		app := core.New(channel.Key{}, core.App{}, cli.New(cli.Config{Out: out}))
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
		app := core.New(channel.Key{}, core.App{}, cli.New(cli.Config{Out: out}))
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
		app := core.New(channel.Key{}, core.App{}, cli.New(cli.Config{Out: out}))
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
		app := core.New(channel.Key{}, core.App{}, cli.New(cli.Config{Out: out}))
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
		app := core.New(channel.Key{}, core.App{}, cli.New(cli.Config{Out: &bytes.Buffer{}}))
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
		app := core.New(channel.Key{}, core.App{}, cli.New(cli.Config{Out: out}))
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
