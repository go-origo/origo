package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

func TestPositionalArgumentsPreferCommandFieldsOverMiddleware(t *testing.T) {
	type mwIn struct {
		Env    string `json:"env"`
		Second string `json:"second"`
	}
	type cmdIn struct {
		First  string `json:"first"`
		Second string `json:"second"`
		Third  string `json:"third"`
	}
	var gotEnv, gotMwSecond string
	var gotCmd cmdIn
	buf := &bytes.Buffer{}
	app := core.New(channel.Key{}, core.App{}, cli.New(cli.Config{Out: buf}))
	app.With(func(ctx context.Context, in mwIn, next core.Next) core.NoErrors {
		gotEnv, gotMwSecond = in.Env, in.Second
		err := next(ctx)
		return err
	}).CLI("run").Command(func(_ context.Context, in cmdIn) (cmdIn, core.NoErrors) {
		gotCmd = in
		return in, nil
	})
	if err := app.Exec(t.Context(), "run", "one", "two", "three"); err != nil {
		t.Fatalf("Exec positional = %v", err)
	}
	if gotCmd != (cmdIn{"one", "two", "three"}) || gotMwSecond != "two" || gotEnv != "" {
		t.Fatalf("positional got cmd=%+v mw=(%q,%q)", gotCmd, gotEnv, gotMwSecond)
	}
	if err := app.Exec(t.Context(), "run", "--env", "prod", "uno", "dos", "tres"); err != nil {
		t.Fatalf("Exec with flag = %v", err)
	}
	if gotCmd != (cmdIn{"uno", "dos", "tres"}) || gotMwSecond != "dos" || gotEnv != "prod" {
		t.Fatalf("flag+positional got cmd=%+v mw=(%q,%q)", gotCmd, gotEnv, gotMwSecond)
	}
}

func TestSliceFlagKinds(t *testing.T) {
	run := func(args ...string) (string, error) {
		buf := &bytes.Buffer{}
		app := core.New(channel.Key{}, core.App{}, cli.New(cli.Config{Out: buf}))
		app.CLI("tag").Command(func(_ context.Context, in sliceKindsIn) (sliceKindsIn, core.NoErrors) {
			return in, nil
		})
		err := app.Exec(t.Context(), append([]string{"tag"}, args...)...)
		return buf.String(), err
	}
	out, err := run("--tags", "a", "--tags", "b", "--ids", "1,2")
	var got struct {
		Tags []string `json:"tags"`
		IDs  []string `json:"ids"`
	}
	if err != nil || json.Unmarshal([]byte(out), &got) != nil || !slices.Equal(got.Tags, []string{"a", "b"}) || !slices.Equal(got.IDs, []string{"1", "2"}) {
		t.Fatalf("out=%q err=%v", out, err)
	}
	if _, err := run("--ids", "1", "--ids", "2"); err == nil || !strings.Contains(err.Error(), "--ids specified more than once") {
		t.Fatalf("repeated TextUnmarshaler slice err = %v", err)
	}
}

type signedIn struct {
	Offset int           `json:"offset"`
	Shift  time.Duration `json:"shift"`
	Ratio  float64       `json:"ratio"`
}

func TestSingleDashTokens(t *testing.T) {
	buf := &bytes.Buffer{}
	app := core.New(channel.Key{}, core.App{}, cli.New(cli.Config{Out: buf}))
	app.CLI("move").Command(func(_ context.Context, in signedIn) (signedIn, core.NoErrors) {
		return in, nil
	})
	if err := app.Exec(t.Context(), "move", "-5", "-1h", "-.5"); err != nil {
		t.Fatalf("negative positionals: %v", err)
	}
	if out := buf.String(); !strings.Contains(out, `"offset": -5`) || !strings.Contains(out, `"shift": "-1h0m0s"`) || !strings.Contains(out, `"ratio": -0.5`) {
		t.Fatalf("out = %s", out)
	}

	if got := create(t, "-title", "Milk", "-dryRun"); got.Title != "Milk" || !got.DryRun {
		t.Fatalf("single-dash known flags = %+v", got)
	}
	for want, args := range map[string][]string{
		"unknown flag --titel": {"-titel", "Milk"},
		"unknown flag --y":     {"Milk", "-y"},
	} {
		_, err := exec(t, append([]string{"todo", "create"}, args...)...)
		if core.ExitCode(err) != 2 || err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%q err = %v, want %q", args, err, want)
		}
	}
}
