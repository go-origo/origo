package core

import (
	"errors"
	"testing"

	"github.com/go-origo/origo/internal/channel"
)

func TestHasChannel(t *testing.T) {
	app := New(App{}, &testChannel{name: "cli"})
	if !app.HasChannel(channel.Key{}, "cli") || app.HasChannel(channel.Key{}, "http") {
		t.Error("HasChannel does not follow the channels of the app")
	}
	var unset Ext[App]
	if unset.HasChannel(channel.Key{}, "cli") {
		t.Error("an extension without an app has a channel")
	}
}

type checkedValue struct {
	Priority int           `json:"priority" validate:"min=1,max=5"`
	Lines    []checkedLine `json:"lines"`
}

type checkedLine struct {
	SKU string `json:"sku" validate:"required"`
}

func TestBuiltCheckValue(t *testing.T) {
	app := New(App{}, &testChannel{name: "http"})
	built := app.Built(channel.Key{})
	requireBuild(t, app)
	good := checkedValue{Priority: 5, Lines: []checkedLine{{"a"}}}
	for _, v := range []any{good, &good} {
		if err := built.CheckValue(channel.Key{}, v); err != nil {
			t.Errorf("CheckValue(%T) = %v", v, err)
		}
	}
	err := built.CheckValue(channel.Key{}, &checkedValue{Priority: 9, Lines: []checkedLine{{}}})
	var e *Error
	if !errors.As(err, &e) || e.Base() != CategoryInvalid || len(e.Fields) != 2 || e.Fields[0].Field != "priority" || e.Fields[1].Field != "lines[0].sku" {
		t.Errorf("CheckValue of a bad value = %#v", err)
	}
	if err := built.CheckValue(channel.Key{}, 1); err == nil {
		t.Error("CheckValue accepted an int")
	}
	if err := built.CheckValue(channel.Key{}, struct {
		A int `validate:"nope"`
	}{}); err == nil {
		t.Error("CheckValue accepted an unknown rule")
	}
}
