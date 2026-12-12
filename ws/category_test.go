package ws

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/boot"
)

type noCredit struct {
	core.Custom[noCredit]
}

func (noCredit) Category() core.CategorySpec {
	return core.CategorySpec{Name: "payment_required", Base: core.CategoryForbidden, HTTP: 402}
}

func TestCustomCategoryPayloadHasBase(t *testing.T) {
	app := boot.New(core.App{}, New(Config{}))
	app.WS("pay").Command(func(context.Context, core.NoInput) (core.NoOutput, core.Err[noCredit]) {
		return core.NoOutput{}, noCredit{}
	})
	h, err := Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	got, _ := json.Marshal(dial(t, srv, http.Header{}).call(t, `{"id":1,"method":"pay"}`), json.Deterministic(true))
	want := `{"error":{"base":"forbidden","category":"payment_required","code":"no_credit","data":{},"message":"no credit"},"id":1}`
	if string(got) != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}
