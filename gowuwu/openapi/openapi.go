// Package openapi has the types of an OpenAPI 3.1 document. It imports no channel.
package openapi

type Document struct {
	OpenAPI    string                           `json:"openapi"`
	Info       Info                             `json:"info"`
	Paths      map[string]map[string]*Operation `json:"paths"` // by path and lowercase method
	Components Components                       `json:"components,omitzero"`
}

type Info struct {
	Title   string `json:"title"`
	Version string `json:"version"`
}

type Components struct {
	Schemas         map[string]*Schema        `json:"schemas,omitempty"`
	SecuritySchemes map[string]SecurityScheme `json:"securitySchemes,omitempty"`
}

type SecurityScheme struct {
	Type   string `json:"type"`
	In     string `json:"in,omitzero"`
	Name   string `json:"name,omitzero"`
	Scheme string `json:"scheme,omitzero"`
}

type Operation struct {
	Summary     string                `json:"summary,omitzero"`
	Description string                `json:"description,omitzero"`
	Parameters  []Parameter           `json:"parameters,omitempty"`
	RequestBody *Body                 `json:"requestBody,omitzero"`
	Responses   map[string]*Response  `json:"responses"`
	Security    []map[string][]string `json:"security,omitempty"`
}

type Parameter struct {
	Name     string  `json:"name"`
	In       string  `json:"in"`
	Required bool    `json:"required,omitzero"`
	Schema   *Schema `json:"schema"`
}

type Body struct {
	Required bool             `json:"required,omitzero"`
	Content  map[string]Media `json:"content"`
}

type Response struct {
	Description string            `json:"description"`
	Headers     map[string]Header `json:"headers,omitempty"`
	Content     map[string]Media  `json:"content,omitempty"`
}

type (
	Header struct {
		Schema *Schema `json:"schema"`
	}
	Media struct {
		Schema *Schema `json:"schema"`
	}
)

// Schema is a JSON Schema. MCP uses it too.
type Schema struct {
	Ref                  string             `json:"$ref,omitzero"`
	Type                 string             `json:"type,omitzero"`
	Format               string             `json:"format,omitzero"`
	Example              string             `json:"example,omitzero"`
	Enum                 []string           `json:"enum,omitempty"`
	Items                *Schema            `json:"items,omitzero"`
	Properties           map[string]*Schema `json:"properties,omitempty"`
	Required             []string           `json:"required,omitempty"`
	AdditionalProperties *Schema            `json:"additionalProperties,omitzero"`
	OneOf                []*Schema          `json:"oneOf,omitempty"`
	Minimum              *float64           `json:"minimum,omitzero"`
	Maximum              *float64           `json:"maximum,omitzero"`
	MinLength            *int               `json:"minLength,omitzero"`
	MaxLength            *int               `json:"maxLength,omitzero"`
	MinItems             *int               `json:"minItems,omitzero"`
	MaxItems             *int               `json:"maxItems,omitzero"`
	Defs                 map[string]*Schema `json:"$defs,omitempty"`
}
