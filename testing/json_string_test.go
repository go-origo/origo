package origotest_test

import (
	"context"
	"encoding/json/jsontext"
	"reflect"
	"strings"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/mcp"
	"github.com/go-origo/origo/openapi"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
)

type quotedRow struct {
	ID    int64    `json:"id,string" validate:"min=1"`
	Price *float64 `json:"price,string"`
	Count uint     `json:"count"`
}

type quotedInput struct {
	ID int64 `json:"id,string" validate:"min=1"`
	//lint:ignore SA5008 a Sometimes[int64] is written as its number
	Next  core.Sometimes[int64] `json:"next,string,omitzero"` //nolint:staticcheck // as above
	Limit *uint64               `json:"limit,string"`
	Row   quotedRow             `json:"row"`
}

func TestQuotedNumbers(t *testing.T) {
	var plain *core.Command[quotedInput, quotedInput]
	c := origotest.New(t, origo.Options[core.App]{
		Config: origo.Config{Channels: []core.Channel{web.New(web.Config{}), cli.New(cli.Config{}), mcp.New(mcp.Config{})}},
		Register: func(app *core.App) {
			plain = app.HTTP("POST /plain").CLI("plain").MCP("plain").Command(
				func(_ context.Context, in quotedInput) (quotedInput, core.NoErrors) { return in, nil })
		},
	})
	const big = int64(1)<<53 + 1
	limit, price := uint64(1)<<63, 1.5
	in := quotedInput{ID: big, Next: core.Some(big), Limit: &limit, Row: quotedRow{ID: big, Price: &price, Count: 2}}
	origotest.Parity(t, c, plain, in)

	const body = `{"id":"9007199254740993","next":"9007199254740993","limit":"9223372036854775808","row":{"id":"9007199254740993","price":"1.5","count":2}}`
	c.HTTP("POST /plain", origotest.JSON(jsontext.Value(body))).OK().JSONEq(jsontext.Value(body))
	number := strings.Replace(body, `{"id":"9007199254740993"`, `{"id":9007199254740993`, 1)
	c.HTTP("POST /plain", origotest.JSON(jsontext.Value(number))).OK().JSONEq(jsontext.Value(body))
	for _, id := range []string{`""`, `"x"`, `"1.5"`, `"0"`, `true`} {
		c.HTTP("POST /plain", origotest.JSON(jsontext.Value(`{"id":`+id+`,"row":{"id":"1","count":1}}`))).Category(core.CategoryInvalid)
	}

	var doc openapi.Document
	c.HTTP("GET /openapi.json").OK().Decode(&doc)
	got := map[string]*openapi.Schema{}
	for _, name := range []string{"quotedInput", "quotedRow"} {
		for field, schema := range doc.Components.Schemas[name].Properties {
			got[name+"."+field] = schema
		}
	}
	const minOne = "Value must be at least 1."
	want := map[string]openapi.Schema{
		"quotedInput.id":    {Type: "string", Pattern: "^-?[0-9]+$", Description: minOne},
		"quotedInput.next":  {Type: "string", Pattern: "^-?[0-9]+$"},
		"quotedInput.limit": {Type: "string", Pattern: "^[0-9]+$"},
		"quotedRow.id":      {Type: "string", Pattern: "^-?[0-9]+$", Description: minOne},
		"quotedRow.price":   {Type: "string", Pattern: `^-?[0-9]+(\.[0-9]+)?([eE][+-]?[0-9]+)?$`},
		"quotedRow.count":   {Type: "integer"},
	}
	for name, schema := range want {
		if got[name] == nil || !reflect.DeepEqual(*got[name], schema) {
			t.Errorf("schema of %s = %+v, want %+v", name, got[name], schema)
		}
	}
}
