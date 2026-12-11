// Package openapi defines types for OpenAPI 3.1.0 and JSON Schema 2020-12
// documents without depending on any transport channel package.
package openapi

// Document represents a complete OpenAPI 3.1.0 specification.
type Document struct {
	OpenAPI    string                           `json:"openapi"`
	Info       Info                             `json:"info"`
	Paths      map[string]map[string]*Operation `json:"paths"`
	Components Components                       `json:"components,omitzero"`
}

// Info describes API metadata such as title, version, and description.
type Info struct {
	Title       string `json:"title"`
	Version     string `json:"version"`
	Description string `json:"description,omitzero"`
}

// Components holds reusable schemas and security scheme definitions.
type Components struct {
	Schemas         map[string]*Schema        `json:"schemas,omitempty"`
	SecuritySchemes map[string]SecurityScheme `json:"securitySchemes,omitempty"`
}

// SecurityScheme describes an authentication mechanism in OpenAPI components.
type SecurityScheme struct {
	Type   string `json:"type"`
	In     string `json:"in,omitzero"`
	Name   string `json:"name,omitzero"`
	Scheme string `json:"scheme,omitzero"`
}

// Operation describes a single HTTP method on a path.
type Operation struct {
	Summary     string                `json:"summary,omitzero"`
	Description string                `json:"description,omitzero"`
	OperationID string                `json:"operationId,omitzero"`
	Tags        []string              `json:"tags,omitempty"`
	Parameters  []Parameter           `json:"parameters,omitempty"`
	RequestBody *Body                 `json:"requestBody,omitzero"`
	Responses   map[string]*Response  `json:"responses"`
	Security    []map[string][]string `json:"security,omitzero"`
}

// Parameter describes a path, query, header, or cookie parameter.
type Parameter struct {
	Name     string  `json:"name"`
	In       string  `json:"in"`
	Required bool    `json:"required,omitzero"`
	Schema   *Schema `json:"schema"`
}

// Body describes an HTTP request body and its media types.
type Body struct {
	Required bool             `json:"required,omitzero"`
	Content  map[string]Media `json:"content"`
}

// Response describes an HTTP response for a specific status code.
type Response struct {
	Description string            `json:"description"`
	Headers     map[string]Header `json:"headers,omitempty"`
	Content     map[string]Media  `json:"content,omitempty"`
}

// Header describes a single HTTP response header.
type Header struct {
	Schema *Schema `json:"schema"`
}

// Media pairs a media type with its schema.
type Media struct {
	Schema *Schema `json:"schema"`
}

// Schema represents a JSON Schema 2020-12 object used by both OpenAPI and MCP.
type Schema struct {
	Ref                  string             `json:"$ref,omitzero"`
	Type                 string             `json:"type,omitzero"`
	Format               string             `json:"format,omitzero"`
	ContentMediaType     string             `json:"contentMediaType,omitzero"`
	ContentEncoding      string             `json:"contentEncoding,omitzero"`
	Description          string             `json:"description,omitzero"`
	Example              string             `json:"example,omitzero"`
	Examples             []any              `json:"examples,omitempty"`
	Pattern              string             `json:"pattern,omitzero"`
	Enum                 []string           `json:"enum,omitempty"`
	Items                *Schema            `json:"items,omitzero"`
	Properties           map[string]*Schema `json:"properties,omitempty"`
	Required             []string           `json:"required,omitempty"`
	AdditionalProperties *Schema            `json:"additionalProperties,omitzero"`
	OneOf                []*Schema          `json:"oneOf,omitempty"`
	Minimum              *float64           `json:"minimum,omitzero"`
	Maximum              *float64           `json:"maximum,omitzero"`
	ExclusiveMinimum     *float64           `json:"exclusiveMinimum,omitzero"`
	ExclusiveMaximum     *float64           `json:"exclusiveMaximum,omitzero"`
	MultipleOf           *float64           `json:"multipleOf,omitzero"`
	MinLength            *int               `json:"minLength,omitzero"`
	MaxLength            *int               `json:"maxLength,omitzero"`
	MinItems             *int               `json:"minItems,omitzero"`
	MaxItems             *int               `json:"maxItems,omitzero"`
	UniqueItems          bool               `json:"uniqueItems,omitzero"`
	Defs                 map[string]*Schema `json:"$defs,omitempty"`
}
