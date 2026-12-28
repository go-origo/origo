package manifest_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/boot"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/manifest"
	"github.com/go-origo/origo/web"
)

type item struct {
	Done  *time.Time `json:"done"`
	Later *time.Time `json:"later,omitzero"`
}

type csv struct {
	Type string `http:"header=Content-Type"`
	Body string `result:"*"`
}

type full struct {
	core.Conflict[full]
	Limit int     `json:"limit"`
	Until *string `json:"until,omitzero"`
}

func TestBuildDescribesTheAnswers(t *testing.T) {
	app := boot.New(core.App{}, web.New(web.Config{}))
	app.HTTP("GET /item").Command(func(context.Context, core.NoInput) (item, core.Err[full]) { return item{}, nil })
	app.HTTP("GET /csv", web.Undocumented()).Command(func(context.Context, core.NoInput) (csv, core.NoErrors) { return csv{}, nil })
	built, err := app.BuiltApp(channel.Key{})
	if err != nil {
		t.Fatal(err)
	}
	m := manifest.Build(manifest.Source{Built: built})
	find := func(ref string) *manifest.Command {
		t.Helper()
		found := m.Find(ref)
		if len(found) != 1 {
			t.Fatalf("%s: %d commands", ref, len(found))
		}
		return found[0]
	}

	c := find("GET /csv")
	if !c.Undocumented || !c.Output.File {
		t.Errorf("GET /csv: undocumented %t, file %t", c.Undocumented, c.Output.File)
	}
	c = find("GET /item")
	if c.Undocumented || c.Output.File {
		t.Errorf("GET /item: undocumented %t, file %t", c.Undocumented, c.Output.File)
	}
	null := func(s *manifest.Schema) bool { return len(s.OneOf) == 2 && s.OneOf[1].Type == "null" }
	def := m.Defs["item"]
	if !null(def.Properties["done"]) || null(def.Properties["later"]) || !slices.Equal(def.Required, []string{"done"}) {
		t.Errorf("item: %+v", def)
	}
	// An error writes every field, whatever its json options.
	s := c.Errors["http"][0].Schema
	if s.Properties["limit"].Type != "integer" || !null(s.Properties["until"]) || !slices.Equal(s.Required, []string{"limit", "until"}) {
		t.Errorf("full: %+v", s)
	}

	// The OpenAPI document keeps the plain type.
	schemas := built.Schemas("#/")
	schemas.Type(built.Commands[0].Out)
	if s := schemas.Named()["item"].Properties["done"]; s.Type != "string" {
		t.Errorf("done in OpenAPI: %+v", s)
	}
}
