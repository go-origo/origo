package core_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/boot"
	"github.com/go-origo/origo/web"
)

var paymentRequired = core.CategorySpec{Name: "payment_required", Base: core.CategoryForbidden, HTTP: 402, Exit: 10}

type noCredit struct {
	core.Custom[noCredit]
	Balance int `json:"balance"`
}

func (noCredit) Category() core.CategorySpec { return paymentRequired }

// archived only sets Base, so every channel uses Base's mapping.
type archived struct {
	core.Custom[archived]
}

func (archived) Category() core.CategorySpec {
	return core.CategorySpec{Name: "gone", Base: core.CategoryNotFound}
}

func TestCustomCategoryOnEveryChannel(t *testing.T) {
	app := boot.New(core.App{}, web.New(web.Config{}), cli.New(cli.Config{Out: &bytes.Buffer{}, Err: &bytes.Buffer{}}))
	pay := app.HTTP("POST /pay").CLI("pay").Command(func(context.Context, core.NoInput) (core.NoOutput, core.Err[noCredit]) {
		return core.NoOutput{}, noCredit{Balance: 3}
	})
	app.HTTP("GET /old").CLI("old").Command(func(context.Context, core.NoInput) (core.NoOutput, core.Err[archived]) {
		return core.NoOutput{}, archived{}
	})
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}

	_, err := pay.Call(t.Context(), core.NoInput{})
	if f, ok := errors.AsType[noCredit](err); !ok || f.Balance != 3 {
		t.Fatalf("Call = %v, want noCredit", err)
	}
	cliErr := app.Exec(t.Context(), "pay")
	if e, ok := errors.AsType[*core.Error](cliErr); !ok || e.Category != "payment_required" || e.Base() != core.CategoryForbidden {
		t.Fatalf("Exec = %#v, want category payment_required with base forbidden", cliErr)
	}

	h, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]int{"/pay": http.StatusPaymentRequired, "/old": http.StatusNotFound} {
		method := http.MethodPost
		if path == "/old" {
			method = http.MethodGet
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
		if rec.Code != want {
			t.Errorf("%s %s = %d, want %d", method, path, rec.Code, want)
		}
	}

	for args, want := range map[string]int{"pay": 10, "old": 5} {
		if got := core.ExitCode(app.Exec(t.Context(), args)); got != want {
			t.Errorf("exit code of %s = %d, want %d", args, got, want)
		}
	}
	if got := core.ExitCode(noCredit{}); got != 10 {
		t.Errorf("ExitCode(noCredit{}) = %d, want 10", got)
	}
}

var badSpec core.CategorySpec

type badFailure struct {
	core.Custom[badFailure]
}

func (badFailure) Category() core.CategorySpec { return badSpec }

func TestCustomCategoryRejectedAtBuild(t *testing.T) {
	for name, tc := range map[string]struct {
		spec core.CategorySpec
		want string
	}{
		"empty name":    {core.CategorySpec{Base: core.CategoryForbidden}, "use a-z"},
		"bad name":      {core.CategorySpec{Name: "Pay-Me", Base: core.CategoryForbidden}, "use a-z"},
		"built-in name": {core.CategorySpec{Name: "forbidden", Base: core.CategoryForbidden}, "is a built-in category"},
		"internal name": {core.CategorySpec{Name: "internal", Base: core.CategoryForbidden}, "is a built-in category"},
		"no base":       {core.CategorySpec{Name: "pay"}, "Base"},
		"internal base": {core.CategorySpec{Name: "pay", Base: core.CategoryInternal}, "Base"},
		"http 200":      {core.CategorySpec{Name: "pay", Base: core.CategoryForbidden, HTTP: 200}, "HTTP 200"},
		"exit 4":        {core.CategorySpec{Name: "pay", Base: core.CategoryForbidden, Exit: 4}, "Exit 4"},
	} {
		t.Run(name, func(t *testing.T) {
			badSpec = tc.spec
			app := boot.New(core.App{}, web.New(web.Config{}))
			app.HTTP("POST /x").Command(func(context.Context, core.NoInput) (core.NoOutput, core.Err[badFailure]) {
				return core.NoOutput{}, nil
			})
			if err := app.Build(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Build = %v, want an error containing %q", err, tc.want)
			}
		})
	}
}

// overQuota reuses the name payment_required with another mapping.
type overQuota struct {
	core.Custom[overQuota]
}

func (overQuota) Category() core.CategorySpec {
	return core.CategorySpec{Name: "payment_required", Base: core.CategoryLimited}
}

func TestCustomCategoryDefinedTwice(t *testing.T) {
	app := boot.New(core.App{}, web.New(web.Config{}))
	app.HTTP("POST /a").Command(func(context.Context, core.NoInput) (core.NoOutput, core.Err[noCredit]) {
		return core.NoOutput{}, nil
	})
	app.HTTP("POST /b").Command(func(context.Context, core.NoInput) (core.NoOutput, core.Err[overQuota]) {
		return core.NoOutput{}, nil
	})
	if err := app.Build(); err == nil || !strings.Contains(err.Error(), `custom category "payment_required" is defined twice`) {
		t.Fatalf("Build = %v, want a defined twice error", err)
	}
}
