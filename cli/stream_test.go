package cli_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/boot"
)

type streamIn struct {
	N int `json:"n"`
}

type streamItem struct {
	I int `json:"i"`
}

type streamGone struct{ core.NotFound[streamGone] }

func newStreamApp(t *testing.T) (*core.App, *bytes.Buffer) {
	t.Helper()
	buf := &bytes.Buffer{}
	app := boot.New(core.App{}, cli.New(cli.Config{Out: buf}))
	app.CLI("count").Stream(func(_ context.Context, in streamIn, s *core.Stream[streamItem]) core.Err[streamGone] {
		for i := range in.N {
			if err := s.Send(streamItem{i}); err != nil {
				return err
			}
		}
		if in.N == 3 {
			return streamGone{}
		}
		return nil
	})
	return app, buf
}

func TestStreamNDJSON(t *testing.T) {
	app, buf := newStreamApp(t)
	if err := app.Exec(t.Context(), "count", "--n", "2"); err != nil {
		t.Fatal(err)
	}
	if got, want := buf.String(), "{\"i\":0}\n{\"i\":1}\n"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestStreamErrorAfterItems(t *testing.T) {
	app, buf := newStreamApp(t)
	err := app.Exec(t.Context(), "count", "--n", "3")
	var public *core.Error
	if !errors.As(err, &public) || public.Category != core.CategoryNotFound {
		t.Fatalf("err = %v", err)
	}
	if got := buf.String(); got != "{\"i\":0}\n{\"i\":1}\n{\"i\":2}\n" {
		t.Fatalf("items before the error: %q", got)
	}
}

type failWriter struct{ n int }

func (w *failWriter) Write(p []byte) (int, error) {
	w.n++
	return 0, errors.New("broken pipe")
}

func TestStreamWriteErrorStops(t *testing.T) {
	w := &failWriter{}
	app := boot.New(core.App{}, cli.New(cli.Config{Out: w}))
	app.CLI("count").Stream(func(_ context.Context, _ core.NoInput, s *core.Stream[int]) core.NoErrors {
		for i := range 100 {
			if err := s.Send(i); err != nil {
				return err
			}
		}
		return nil
	})
	if err := app.Exec(t.Context(), "count"); err != nil {
		t.Fatal(err)
	}
	if w.n != 1 {
		t.Fatalf("wrote %d times after a write error", w.n)
	}
}

func TestStreamHelp(t *testing.T) {
	app, buf := newStreamApp(t)
	if err := app.Exec(t.Context(), "count", "--help"); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(buf.Bytes(), []byte("Streams NDJSON, one item per line.")) {
		t.Fatalf("help: %s", buf)
	}
}
