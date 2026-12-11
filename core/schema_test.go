package core

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/internal/channel"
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

	app := New(channel.Key{}, App{}, &testChannel{name: "cli"})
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
	app := New(channel.Key{}, App{}, cli)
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
	app := New(channel.Key{}, App{}, cli)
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
	app := New(channel.Key{}, App{}, cli)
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

func TestSchemaNewValidationRules(t *testing.T) {
	type input struct {
		IPv4      string   `json:"ipv4" validate:"ipv4"`
		IPv6      string   `json:"ipv6" validate:"ipv6"`
		IP        string   `json:"ip" validate:"ip"`
		CIDR      string   `json:"cidr" validate:"cidr"`
		Host      string   `json:"host" validate:"hostname"`
		FQDN      string   `json:"fqdn" validate:"fqdn"`
		RFC3339   string   `json:"rfc3339" validate:"datetime=RFC3339"`
		Date      string   `json:"date" validate:"datetime=2006-01-02"`
		Phone     string   `json:"phone" validate:"e164"`
		Version   string   `json:"version" validate:"semver"`
		Color     string   `json:"color" validate:"hexcolor"`
		Lower     string   `json:"lower" validate:"lowercase"`
		Upper     string   `json:"upper" validate:"uppercase"`
		Excludes  string   `json:"excludes" validate:"excludes=bad"`
		Pattern   string   `json:"pattern" validate:"regexp=^[a-z0-9-]+$"`
		UniqueTag []string `json:"unique_tag" validate:"unique,min=1"`
	}

	cli := &testChannel{name: "cli"}
	app := New(channel.Key{}, App{}, cli)
	app.Type[testCustomWidget](Schema{Type: "array", Items: &Schema{Type: "string"}, UniqueItems: true})
	cmd := app.CLI("check").Command(func(context.Context, input) (NoOutput, NoErrors) { return NoOutput{}, nil })
	requireBuild(t, app)

	schemas := cli.built.Schemas("#/$defs/")
	view, _ := cmd.Info().For("cli")
	p := schemas.Object(view.Fields).Properties

	if p["ipv4"].Format != "ipv4" || p["ipv6"].Format != "ipv6" || p["host"].Format != "hostname" || p["rfc3339"].Format != "date-time" {
		t.Fatalf("unexpected formats: ipv4=%#v ipv6=%#v host=%#v rfc3339=%#v", p["ipv4"], p["ipv6"], p["host"], p["rfc3339"])
	}
	if p["date"].Type != "string" || p["date"].Format != "" {
		t.Fatalf("custom layout datetime schema = %#v", p["date"])
	}
	for _, key := range []string{"ip", "cidr", "fqdn", "phone", "version", "color", "lower", "upper", "excludes"} {
		if p[key].Type != "string" || p[key].Format != "" {
			t.Fatalf("%s schema = %#v", key, p[key])
		}
	}
	if p["pattern"].Pattern != "^[a-z0-9-]+$" {
		t.Fatalf("pattern schema = %#v", p["pattern"])
	}
	if !p["unique_tag"].UniqueItems {
		t.Fatalf("unique_tag schema = %#v, want UniqueItems=true", p["unique_tag"])
	}
	assertSchemaInt(t, p["unique_tag"].MinItems, 1)

	cloned := schemas.Type(reflect.TypeFor[testCustomWidget]())
	if !cloned.UniqueItems {
		t.Fatalf("cloneSchema dropped UniqueItems: %#v", cloned)
	}
}

func TestSchemaWithCrossFieldValidation(t *testing.T) {
	type window struct {
		Start time.Time `json:"start" validate:"required"`
		End   time.Time `json:"end" validate:"required,gtfield=Start"`
	}
	type input struct {
		Password string `json:"password" validate:"required,min=8"`
		Confirm  string `json:"confirm" validate:"required,min=8,eqfield=Password"`
		Min      int    `json:"min" validate:"min=1"`
		Max      int    `json:"max" validate:"lte=100,gtefield=Min"`
		Window   window `json:"window"`
	}

	cli := &testChannel{name: "cli"}
	app := New(channel.Key{}, App{}, cli)
	cmd := app.CLI("range").Command(func(context.Context, input) (NoOutput, NoErrors) { return NoOutput{}, nil })
	requireBuild(t, app)

	schemas := cli.built.Schemas("#/$defs/")
	view, _ := cmd.Info().For("cli")
	obj := schemas.Object(view.Fields)
	p := obj.Properties
	assertSchemaInt(t, p["confirm"].MinLength, 8)
	if p["min"].Minimum == nil || *p["min"].Minimum != 1 {
		t.Fatalf("min schema = %#v", p["min"])
	}
	if p["max"].Maximum == nil || *p["max"].Maximum != 100 {
		t.Fatalf("max schema = %#v", p["max"])
	}
	if !slices.Equal(obj.Required, []string{"confirm", "password"}) {
		t.Fatalf("required = %q", obj.Required)
	}
	named := schemas.Named()
	w := named["window"]
	if w == nil || w.Properties["end"] == nil || w.Properties["end"].Format != "date-time" {
		t.Fatalf("named window = %#v", w)
	}
	if !slices.Equal(w.Required, []string{"end", "start"}) {
		t.Fatalf("window required = %q", w.Required)
	}
}

func TestByteSchemas(t *testing.T) {
	type octet byte
	type input struct {
		Slice []byte  `json:"slice" validate:"min=1,max=2,unique"`
		Array [2]byte `json:"array" validate:"len=2,unique"`
		Named []octet `json:"named" validate:"len=2,unique"`
	}
	app := New(channel.Key{}, App{})
	cmd := app.Command(func(context.Context, input) (NoOutput, NoErrors) { return NoOutput{}, nil })
	requireBuild(t, app)
	view, _ := cmd.Info().For("")
	schemas := (&Built{s: app.n.shared}).Schemas("#/$defs/")
	props := schemas.Object(view.Fields).Properties
	for _, name := range []string{"slice", "array"} {
		s := props[name]
		if s.Type != "string" || s.Format != "byte" || s.MinItems != nil || s.MaxItems != nil || s.UniqueItems {
			t.Errorf("%s schema = %#v", name, s)
		}
	}
	s := props["named"]
	if s.Type != "array" || s.Items.Type != "integer" || !s.UniqueItems {
		t.Fatalf("named schema = %#v", s)
	}
	assertSchemaInt(t, s.MinItems, 2)
	assertSchemaInt(t, s.MaxItems, 2)
}

func TestRegisteredSchemaClonesBounds(t *testing.T) {
	app := New(channel.Key{}, App{})
	min, max, gt, lt := 1.0, 2.0, 3.0, 4.0
	minLen, maxLen, minItems, maxItems := 5, 6, 7, 8
	app.Type[time.Duration](Schema{
		Minimum: &min, Maximum: &max, ExclusiveMinimum: &gt, ExclusiveMaximum: &lt,
		MinLength: &minLen, MaxLength: &maxLen, MinItems: &minItems, MaxItems: &maxItems,
	})
	min, max, gt, lt = 0, 0, 0, 0
	minLen, maxLen, minItems, maxItems = 0, 0, 0, 0
	requireBuild(t, app)
	schemas := (&Built{s: app.n.shared}).Schemas("#/$defs/")
	typ := reflect.TypeFor[time.Duration]()
	for range 2 {
		s := schemas.Type(typ)
		if *s.Minimum != 1 || *s.Maximum != 2 || *s.ExclusiveMinimum != 3 || *s.ExclusiveMaximum != 4 ||
			*s.MinLength != 5 || *s.MaxLength != 6 || *s.MinItems != 7 || *s.MaxItems != 8 {
			t.Fatalf("schema bounds changed: %#v", s)
		}
		*s.Minimum, *s.Maximum, *s.ExclusiveMinimum, *s.ExclusiveMaximum = 0, 0, 0, 0
		*s.MinLength, *s.MaxLength, *s.MinItems, *s.MaxItems = 0, 0, 0, 0
	}
}

func TestSchemaNewFormatRules(t *testing.T) {
	type input struct {
		ID    string        `json:"id" validate:"ulid"`
		Blob  string        `json:"blob" validate:"base64"`
		Raw   string        `json:"raw" validate:"json"`
		PIN   string        `json:"pin" validate:"digits=06"`
		Code  string        `json:"code" validate:"regexp=^9+$,digits=4"`
		Price float64       `json:"price" validate:"multipleof=0.01"`
		Count *int          `json:"count" validate:"multipleof=5"`
		Slot  time.Duration `json:"slot" validate:"multipleof=15m"`
		Due   time.Time     `json:"due" validate:"after=now,before=2030-01-01"`
		Zone  string        `json:"zone" validate:"timezone"`
		MAC   string        `json:"hw" validate:"mac"`
	}
	app := New(channel.Key{}, App{}, &testChannel{name: "cli"})
	cmd := app.CLI("inspect").Command(func(context.Context, input) (NoOutput, NoErrors) { return NoOutput{}, nil })
	requireBuild(t, app)
	schemas := app.n.channelNames["cli"].(*testChannel).built.Schemas("#/$defs/")
	view, _ := cmd.Info().For("cli")
	p := schemas.Object(view.Fields).Properties
	if p["id"].Pattern != `^[0-7][0-9A-HJKMNP-TV-Za-hjkmnp-tv-z]{25}$` {
		t.Fatalf("ulid schema = %#v", p["id"])
	}
	if p["blob"].ContentEncoding != "base64" || p["raw"].ContentMediaType != "application/json" {
		t.Fatalf("blob = %#v, raw = %#v", p["blob"], p["raw"])
	}
	if p["pin"].Pattern != "^[0-9]{6}$" || p["code"].Pattern != "^9+$" {
		t.Fatalf("pin = %q, code = %q", p["pin"].Pattern, p["code"].Pattern)
	}
	if p["price"].MultipleOf == nil || *p["price"].MultipleOf != 0.01 || p["count"].MultipleOf == nil || *p["count"].MultipleOf != 5 {
		t.Fatalf("price = %#v, count = %#v", p["price"], p["count"])
	}
	if p["slot"].MultipleOf != nil || !strings.Contains(p["slot"].Description, "must be a multiple of 15m") {
		t.Fatalf("slot = %#v", p["slot"])
	}
	if !strings.Contains(p["due"].Description, "must be in the future") || !strings.Contains(p["due"].Description, "must be before 2030-01-01") {
		t.Fatalf("due = %#v", p["due"])
	}
	if p["zone"].Format != "" || p["zone"].Pattern != "" || p["hw"].Format != "" {
		t.Fatalf("zone = %#v, hw = %#v", p["zone"], p["hw"])
	}
	cp := cloneSchema(p["price"])
	*cp.MultipleOf = 1
	if *p["price"].MultipleOf != 0.01 {
		t.Fatal("cloneSchema shares MultipleOf")
	}
}
