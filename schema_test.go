package gowuwu

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestSchemaCompiledValidationConstraints(t *testing.T) {
	type input struct {
		Title    *string        `json:"z_title" validate:"required,min=2,max=12,len=5"`
		Tags     []string       `json:"tags" validate:"gt=1,lt=4"`
		Fixed    [2]int         `json:"fixed" validate:"len=2"`
		Number   *float64       `json:"a_number" validate:"required,min=0,gte=1,gt=2,max=10,lte=9,lt=8"`
		Choice   string         `json:"choice" validate:"oneof=zebra ant ant beetle"`
		Email    string         `json:"email" validate:"email"`
		URL      *string        `json:"url" validate:"url"`
		UUID     string         `json:"uuid" validate:"uuid"`
		Duration *time.Duration `json:"duration" validate:"min=1s,max=5m,gt=2s,gte=3s,lt=4m,lte=3m"`
	}

	app := New(App{}, &testChannel{name: "cli"})
	cmd := app.CLI("inspect").Command(func(context.Context, input) (NoOutput, NoErrors) { return NoOutput{}, nil })
	requireBuild(t, app)
	channel := app.n.channelNames["cli"].(*testChannel)
	schemas := channel.built.Schemas("#/$defs/")
	view, _ := cmd.Info().For("cli")
	object := schemas.Object(view.Fields)
	if !slices.Equal(object.Required, []string{"a_number", "z_title"}) {
		t.Fatalf("required = %q", object.Required)
	}
	p := object.Properties
	assertSchemaInt(t, p["z_title"].MinLength, 5)
	assertSchemaInt(t, p["z_title"].MaxLength, 5)
	assertSchemaInt(t, p["tags"].MinItems, 2)
	assertSchemaInt(t, p["tags"].MaxItems, 3)
	assertSchemaInt(t, p["fixed"].MinItems, 2)
	assertSchemaInt(t, p["fixed"].MaxItems, 2)
	n := p["a_number"]
	if n.Type != "number" || n.Minimum == nil || *n.Minimum != 1 || n.Maximum == nil || *n.Maximum != 9 ||
		n.ExclusiveMinimum == nil || *n.ExclusiveMinimum != 2 || n.ExclusiveMaximum == nil || *n.ExclusiveMaximum != 8 {
		t.Fatalf("number schema = %#v", n)
	}
	if p["url"].Type != "string" || p["email"].Format != "email" || p["url"].Format != "uri" || p["uuid"].Format != "uuid" {
		t.Fatalf("formats = %#v, %#v, %#v", p["email"], p["url"], p["uuid"])
	}
	if !slices.Equal(p["choice"].Enum, []string{"ant", "beetle", "zebra"}) {
		t.Fatalf("enum = %q", p["choice"].Enum)
	}
	d := p["duration"]
	if d.Type != "string" || d.Format != "" || d.Pattern != `^-?([0-9]+(\.[0-9]+)?(ns|us|µs|μs|ms|s|m|h))+$` ||
		d.Example != "1m30s" || d.Minimum != nil || d.Maximum != nil || d.ExclusiveMinimum != nil || d.ExclusiveMaximum != nil {
		t.Fatalf("duration schema = %#v", d)
	}
	for _, bound := range []string{"at least 1s", "at most 5m", "greater than 2s", "at least 3s", "less than 4m", "at most 3m"} {
		if !strings.Contains(d.Description, bound) {
			t.Errorf("missing %q in duration description %q", bound, d.Description)
		}
	}
}

func assertSchemaInt(t *testing.T, got *int, want int) {
	t.Helper()
	if got == nil || *got != want {
		t.Fatalf("want schema bound %d, got %v", want, got)
	}
}

func TestSchemaCustomDurationWins(t *testing.T) {
	type input struct {
		Delay *time.Duration `json:"delay" validate:"max=5m"`
	}
	cli := &testChannel{name: "cli"}
	app := New(App{}, cli)
	app.Type[time.Duration](Schema{Type: "string", Pattern: "custom pattern", Example: "2s", Description: "Custom duration."})
	cmd := app.CLI("duration").Command(func(context.Context, input) (NoOutput, NoErrors) { return NoOutput{}, nil })
	requireBuild(t, app)
	schemas := cli.built.Schemas("#/$defs/")
	view, _ := cmd.Info().For("cli")
	d := schemas.Field(view.Fields[0])
	if d.Pattern != "custom pattern" || d.Example != "2s" || d.Description != "Custom duration. Value must be at most 5m." {
		t.Fatalf("custom field = %#v", d)
	}
	if original := schemas.Type(reflect.TypeFor[time.Duration]()); original.Description != "Custom duration." {
		t.Fatalf("registered schema was mutated: %#v", original)
	}
}

type schemaCycleA struct {
	Z string        `json:"z"`
	B *schemaCycleB `json:"b,omitempty"`
	A string        `json:"a,omitempty" validate:"required,oneof=zeta alpha"`
}

type schemaCycleB struct {
	Many []schemaCycleA `json:"many"`
	Self *schemaCycleB  `json:"self,omitempty"`
}

type schemaAnonymousCycle []struct {
	Again schemaAnonymousCycle `json:"again,omitempty"`
}

func TestSchemaRecursiveTypesAndStableOutput(t *testing.T) {
	cli := &testChannel{name: "cli"}
	app := New(App{}, cli)
	app.CLI("schema").Command(emptyCommand)
	requireBuild(t, app)

	var previous []byte
	for range 10 {
		schemas := cli.built.Schemas("#/$defs/")
		if root := schemas.Type(reflect.TypeFor[*schemaCycleA]()); root.Ref != "#/$defs/schemaCycleA" {
			t.Fatalf("root = %#v", root)
		}
		named := schemas.Named()
		a, b := named["schemaCycleA"], named["schemaCycleB"]
		if len(named) != 2 || a.Properties["b"].Ref != "#/$defs/schemaCycleB" ||
			b.Properties["self"].Ref != "#/$defs/schemaCycleB" ||
			b.Properties["many"].Items.Ref != "#/$defs/schemaCycleA" {
			t.Fatalf("named = %#v", named)
		}
		if !slices.Equal(a.Required, []string{"a", "z"}) || !slices.Equal(a.Properties["a"].Enum, []string{"alpha", "zeta"}) {
			t.Fatalf("required = %q, enum = %q", a.Required, a.Properties["a"].Enum)
		}
		cycle := schemas.Type(reflect.TypeFor[schemaAnonymousCycle]())
		if cycle.Type != "array" || cycle.Items.Type != "object" || cycle.Items.Properties["again"] == nil {
			t.Fatalf("anonymous cycle = %#v", cycle)
		}
		current, err := json.Marshal(named, json.Deterministic(true))
		if err != nil {
			t.Fatal(err)
		}
		if previous != nil && !bytes.Equal(previous, current) {
			t.Fatalf("schemas changed between passes: %s vs %s", previous, current)
		}
		previous = current
	}
}

type testCustomWidget struct {
	K string `json:"k"`
}

func (*testCustomWidget) UnmarshalText([]byte) error { return nil }

func TestRegisteredTypeSchemaNotMutatedDirectly(t *testing.T) {
	cli := &testChannel{name: "cli"}
	app := New(App{}, cli)
	app.Type[testCustomWidget](Schema{
		Type:        "object",
		Description: "Original",
		Enum:        []string{"b", "a"},
		Properties: map[string]*Schema{
			"k": {Type: "string", Description: "Inner"},
		},
	})
	app.CLI("ping").Command(emptyCommand)
	requireBuild(t, app)

	schemas := cli.built.Schemas("#/$defs/")
	wt := reflect.TypeFor[testCustomWidget]()
	first := schemas.Type(wt)
	first.Description = "Mutated"
	first.Enum[0] = "z"
	first.Properties["k"].Description = "Corrupted"
	first.Required = append(first.Required, "k")

	second := schemas.Type(wt)
	if second.Description != "Original" {
		t.Fatalf("Description mutated: %q", second.Description)
	}
	if !slices.Equal(second.Enum, []string{"b", "a"}) {
		t.Fatalf("Enum mutated: %q", second.Enum)
	}
	if second.Properties["k"].Description != "Inner" {
		t.Fatalf("nested Property mutated: %q", second.Properties["k"].Description)
	}
	if len(second.Required) != 0 {
		t.Fatalf("Required mutated: %q", second.Required)
	}
}
