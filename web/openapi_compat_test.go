package web_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/openapi"
	"github.com/go-origo/origo/web"
)

type compatNotFound struct {
	core.NotFound[compatNotFound]
	Resource string `json:"resource"`
	Hint     string `http:"header=X-Hint"`
}

type compatConflict struct {
	core.Conflict[compatConflict]
}

type compatCustomStatus struct {
	core.Forbidden[compatCustomStatus] `http:"status=499" message:"custom status"`
}

type compatMeta struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type compatNode struct {
	ID       string            `json:"id" validate:"required,uuid"`
	Children []*compatNode     `json:"children,omitempty"`
	Meta     map[string]string `json:"meta,omitempty"`
}

type compatCreateIn struct {
	Tenant    string        `json:"tenant" http:"path=tenant" validate:"required,min=2,max=32"`
	DryRun    bool          `json:"dryRun" http:"query=dryRun"`
	TraceID   string        `http:"header=X-Trace-ID" validate:"uuid"`
	Session   string        `http:"cookie=sid"`
	Email     string        `json:"email" validate:"required,email"`
	Website   string        `json:"website,omitempty" validate:"url"`
	Host      string        `json:"host,omitempty" validate:"hostname"`
	ClientIP4 string        `json:"clientIp4,omitempty" validate:"ipv4"`
	ClientIP6 string        `json:"clientIp6,omitempty" validate:"ipv6"`
	Slug      string        `json:"slug" validate:"required,regexp=^[a-z][a-z0-9-]*$"`
	IssuedAt  string        `json:"issuedAt,omitempty" validate:"datetime=RFC3339"`
	Role      string        `json:"role" validate:"oneof=admin member viewer"`
	Tags      []string      `json:"tags" validate:"min=1,max=5,unique"`
	Timeout   time.Duration `json:"timeout"`
	CreatedAt time.Time     `json:"createdAt"`
	Payload   []byte        `json:"payload,omitempty"`
	Score     float64       `json:"score" validate:"gt=0,lte=100"`
	Count     int           `json:"count" validate:"gte=1,lt=10"`
	Root      *compatNode   `json:"root,omitempty"`
	Extra     compatMeta    `json:"extra"`
}

type compatCreateOut struct {
	Status   int        `http:"status=200,201"`
	Location string     `http:"header=Location"`
	Warnings []string   `http:"header=X-Warning"`
	Node     compatNode `result:"*"`
}

type compatFileIn struct {
	Path string `json:"path"`
}

type compatFileOut struct {
	Type string `http:"header=Content-Type" default:"application/octet-stream"`
	Data []byte `result:"*"`
}

type compatToken string

func (*compatToken) UnmarshalText(b []byte) error {
	_ = b
	return nil
}

func buildCompatApp() *core.App {
	app := core.New(core.App{}, web.New(web.Config{
		Title:       "Compat API",
		Version:     "2.1.0",
		Description: "OpenAPI 3.1.0 compatibility surface",
	}))
	app.Type[compatToken](core.Schema{
		Type:        "string",
		Pattern:     `^tok_[a-z0-9]{8}$`,
		Format:      "token",
		Description: "Opaque bearer token.",
	})
	app.OnOpenAPI(func(doc *openapi.Document) {
		doc.Components.SecuritySchemes = map[string]openapi.SecurityScheme{
			"bearerAuth": {Type: "http", Scheme: "bearer"},
			"apiKeyAuth": {Type: "apiKey", In: "header", Name: "X-API-Key"},
		}
		for _, ops := range doc.Paths {
			for _, op := range ops {
				if op.OperationID != "healthCheck" {
					op.Security = []map[string][]string{{"bearerAuth": {}}}
				}
			}
		}
	})

	app.HTTP("GET /health").
		Doc(core.Doc{Summary: "Health", OperationID: "healthCheck"}).
		Command(func(context.Context, core.NoInput) (string, core.NoErrors) {
			return "ok", nil
		})

	app.HTTP("POST /tenants/{tenant}/accounts").
		Doc(core.Doc{Summary: "Create account", Description: "Creates an account", OperationID: "createAccount"}).
		Command(func(context.Context, compatCreateIn) (compatCreateOut, core.Err3[compatNotFound, compatConflict, compatCustomStatus]) {
			return compatCreateOut{}, nil
		})

	app.HTTP("GET /tenants/{tenant}/accounts").
		Command(func(context.Context, struct {
			Tenant string      `json:"tenant" http:"path=tenant"`
			Token  compatToken `json:"token" http:"query=token"`
		}) ([]compatNode, core.NoErrors) {
			return nil, nil
		})

	app.HTTP("GET /assets/{path...}").
		Doc(core.Doc{Summary: "Get asset", OperationID: "getAsset"}).
		Command(func(context.Context, compatFileIn) (compatFileOut, core.Err[compatNotFound]) {
			return compatFileOut{}, nil
		})

	// Raw handler must stay out of OpenAPI even with Doc.OperationID.
	app.HTTP("GET /raw/{rest...}").
		Doc(core.Doc{Summary: "Raw", OperationID: "rawHandler"}).
		Handler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))

	return app
}

func TestOpenAPI310CompatAndCodegenReadiness(t *testing.T) {
	app := buildCompatApp()
	specBytes, err := web.Spec(app)
	if err != nil {
		t.Fatal(err)
	}

	var doc map[string]any
	if err := json.Unmarshal(specBytes, &doc); err != nil {
		t.Fatalf("Spec is not valid JSON: %v", err)
	}

	if doc["openapi"] != "3.1.0" {
		t.Fatalf("openapi = %v, want 3.1.0", doc["openapi"])
	}
	info, ok := doc["info"].(map[string]any)
	if !ok || nonEmptyString(info["title"]) == "" || nonEmptyString(info["version"]) == "" || nonEmptyString(info["description"]) == "" {
		t.Fatalf("invalid info object: %#v", doc["info"])
	}

	components, _ := doc["components"].(map[string]any)
	compSchemas, _ := components["schemas"].(map[string]any)
	if len(compSchemas) == 0 {
		t.Fatalf("expected non-empty components.schemas")
	}
	secSchemes, _ := components["securitySchemes"].(map[string]any)
	for name, rawScheme := range secSchemes {
		scheme, ok := rawScheme.(map[string]any)
		if !ok || nonEmptyString(scheme["type"]) == "" {
			t.Fatalf("securityScheme %q invalid: %#v", name, rawScheme)
		}
		switch scheme["type"] {
		case "http":
			if nonEmptyString(scheme["scheme"]) == "" {
				t.Fatalf("http securityScheme %q missing scheme", name)
			}
		case "apiKey":
			if nonEmptyString(scheme["in"]) == "" || nonEmptyString(scheme["name"]) == "" {
				t.Fatalf("apiKey securityScheme %q missing in/name", name)
			}
		}
	}

	for name, rawSchema := range compSchemas {
		schema, ok := rawSchema.(map[string]any)
		if !ok {
			t.Fatalf("component schema %q is not an object: %#v", name, rawSchema)
		}
		validateSchema(t, "components.schemas."+name, schema, compSchemas)
	}

	paths, ok := doc["paths"].(map[string]any)
	if !ok || len(paths) == 0 {
		t.Fatalf("paths invalid or empty: %#v", doc["paths"])
	}
	if _, leaked := paths["/raw/{rest}"]; leaked {
		t.Fatalf("raw handler leaked into paths: %#v", paths)
	}
	if _, ok := paths["/assets/{path}"]; !ok {
		t.Fatalf("expected wildcard path normalized to /assets/{path}, got %v", paths)
	}

	seenOpIDs := map[string]bool{}
	validMethods := map[string]bool{
		"get": true, "put": true, "post": true, "delete": true,
		"options": true, "head": true, "patch": true, "trace": true,
	}

	for pathKey, rawItem := range paths {
		if !strings.HasPrefix(pathKey, "/") {
			t.Fatalf("path %q must start with /", pathKey)
		}
		if strings.Contains(pathKey, "...") || strings.Contains(pathKey, "{$}") {
			t.Fatalf("path %q contains Go ServeMux syntax", pathKey)
		}
		pathParams := extractPathParams(t, pathKey)

		item, ok := rawItem.(map[string]any)
		if !ok || len(item) == 0 {
			t.Fatalf("path item %q is empty or not an object", pathKey)
		}
		for method, rawOp := range item {
			if !validMethods[method] {
				t.Fatalf("path %q has non-lowercase/invalid method %q", pathKey, method)
			}
			op, ok := rawOp.(map[string]any)
			if !ok {
				t.Fatalf("%s %s operation is not an object", method, pathKey)
			}
			opLoc := strings.ToUpper(method) + " " + pathKey

			if rawID, hasID := op["operationId"]; hasID {
				id := nonEmptyString(rawID)
				if id == "" {
					t.Fatalf("%s has empty operationId", opLoc)
				}
				if seenOpIDs[id] {
					t.Fatalf("duplicate operationId %q at %s", id, opLoc)
				}
				seenOpIDs[id] = true
			}

			if rawSec, hasSec := op["security"]; hasSec {
				secList, ok := rawSec.([]any)
				if !ok {
					t.Fatalf("%s security is not an array", opLoc)
				}
				for _, entry := range secList {
					reqMap, ok := entry.(map[string]any)
					if !ok {
						t.Fatalf("%s security requirement is not an object", opLoc)
					}
					for schemeName := range reqMap {
						if secSchemes[schemeName] == nil {
							t.Fatalf("%s references unknown securityScheme %q", opLoc, schemeName)
						}
					}
				}
			}

			declaredPathParams := map[string]bool{}
			if rawParams, hasParams := op["parameters"]; hasParams {
				params, ok := rawParams.([]any)
				if !ok {
					t.Fatalf("%s parameters is not an array", opLoc)
				}
				for _, rawP := range params {
					p, ok := rawP.(map[string]any)
					if !ok {
						t.Fatalf("%s parameter is not an object", opLoc)
					}
					pName := nonEmptyString(p["name"])
					pIn := nonEmptyString(p["in"])
					if pName == "" || (pIn != "path" && pIn != "query" && pIn != "header" && pIn != "cookie") {
						t.Fatalf("%s invalid parameter %#v", opLoc, p)
					}
					if pIn == "path" {
						if p["required"] != true {
							t.Fatalf("%s path param %q must have required=true", opLoc, pName)
						}
						declaredPathParams[pName] = true
					}
					schema, ok := p["schema"].(map[string]any)
					if !ok {
						t.Fatalf("%s param %q missing schema", opLoc, pName)
					}
					validateSchema(t, opLoc+".param."+pName, schema, compSchemas)
				}
			}
			if len(declaredPathParams) != len(pathParams) {
				t.Fatalf("%s path params mismatch: template=%v declared=%v", opLoc, pathParams, declaredPathParams)
			}
			for name := range pathParams {
				if !declaredPathParams[name] {
					t.Fatalf("%s template param {%s} missing from operation parameters", opLoc, name)
				}
			}

			if rawBody, hasBody := op["requestBody"]; hasBody {
				bodyObj, ok := rawBody.(map[string]any)
				if !ok {
					t.Fatalf("%s requestBody is not an object", opLoc)
				}
				content, ok := bodyObj["content"].(map[string]any)
				if !ok || len(content) == 0 {
					t.Fatalf("%s requestBody missing content", opLoc)
				}
				for mt, rawMedia := range content {
					media, ok := rawMedia.(map[string]any)
					if !ok {
						t.Fatalf("%s requestBody media %q invalid", opLoc, mt)
					}
					schema, ok := media["schema"].(map[string]any)
					if !ok {
						t.Fatalf("%s requestBody media %q missing schema", opLoc, mt)
					}
					validateSchema(t, opLoc+".requestBody."+mt, schema, compSchemas)
				}
			}

			responses, ok := op["responses"].(map[string]any)
			if !ok || len(responses) == 0 {
				t.Fatalf("%s responses missing or empty", opLoc)
			}
			for statusKey, rawResp := range responses {
				if statusKey != "default" {
					code, err := strconv.Atoi(statusKey)
					if err != nil || len(statusKey) != 3 || code < 100 || code > 599 {
						t.Fatalf("%s invalid HTTP status key %q", opLoc, statusKey)
					}
				}
				resp, ok := rawResp.(map[string]any)
				if !ok {
					t.Fatalf("%s response %q is not an object", opLoc, statusKey)
				}
				if nonEmptyString(resp["description"]) == "" {
					t.Fatalf("%s response %q missing non-empty description", opLoc, statusKey)
				}
				if rawHdrs, hasHdrs := resp["headers"]; hasHdrs {
					hdrs, ok := rawHdrs.(map[string]any)
					if !ok {
						t.Fatalf("%s response %q headers is not an object", opLoc, statusKey)
					}
					for hName, rawHdr := range hdrs {
						hdr, ok := rawHdr.(map[string]any)
						if !ok {
							t.Fatalf("%s response %q header %q invalid", opLoc, statusKey, hName)
						}
						schema, ok := hdr["schema"].(map[string]any)
						if !ok {
							t.Fatalf("%s response %q header %q missing schema", opLoc, statusKey, hName)
						}
						validateSchema(t, opLoc+".response."+statusKey+".header."+hName, schema, compSchemas)
					}
				}
				if rawContent, hasContent := resp["content"]; hasContent {
					content, ok := rawContent.(map[string]any)
					if !ok || len(content) == 0 {
						t.Fatalf("%s response %q content empty or invalid", opLoc, statusKey)
					}
					for mt, rawMedia := range content {
						media, ok := rawMedia.(map[string]any)
						if !ok {
							t.Fatalf("%s response %q media %q invalid", opLoc, statusKey, mt)
						}
						schema, ok := media["schema"].(map[string]any)
						if !ok {
							t.Fatalf("%s response %q media %q missing schema", opLoc, statusKey, mt)
						}
						validateSchema(t, opLoc+".response."+statusKey+"."+mt, schema, compSchemas)
					}
				}
			}
		}
	}

	// Verify operationId propagation vs omission.
	if op := pathOp(t, paths, "/health", "get"); op["operationId"] != "healthCheck" {
		t.Fatalf("/health operationId = %v, want healthCheck", op["operationId"])
	}
	if op := pathOp(t, paths, "/tenants/{tenant}/accounts", "post"); op["operationId"] != "createAccount" {
		t.Fatalf("POST /tenants/{tenant}/accounts operationId = %v, want createAccount", op["operationId"])
	}
	if op := pathOp(t, paths, "/tenants/{tenant}/accounts", "get"); op["operationId"] != nil {
		t.Fatalf("GET /tenants/{tenant}/accounts should omit operationId, got %v", op["operationId"])
	}

	// Verify specific schema keywords (format, pattern, bounds, array items).
	accountPost := pathOp(t, paths, "/tenants/{tenant}/accounts", "post")
	reqProps := accountPost["requestBody"].(map[string]any)["content"].(map[string]any)["application/json"].(map[string]any)["schema"].(map[string]any)["properties"].(map[string]any)
	if reqProps["email"].(map[string]any)["format"] != "email" {
		t.Fatalf("email format = %v", reqProps["email"])
	}
	if reqProps["website"].(map[string]any)["format"] != "uri" {
		t.Fatalf("website format = %v", reqProps["website"])
	}
	if reqProps["host"].(map[string]any)["format"] != "hostname" {
		t.Fatalf("host format = %v", reqProps["host"])
	}
	if reqProps["clientIp4"].(map[string]any)["format"] != "ipv4" {
		t.Fatalf("clientIp4 format = %v", reqProps["clientIp4"])
	}
	if reqProps["clientIp6"].(map[string]any)["format"] != "ipv6" {
		t.Fatalf("clientIp6 format = %v", reqProps["clientIp6"])
	}
	if reqProps["issuedAt"].(map[string]any)["format"] != "date-time" {
		t.Fatalf("issuedAt format = %v", reqProps["issuedAt"])
	}
	if reqProps["slug"].(map[string]any)["pattern"] != `^[a-z][a-z0-9-]*$` {
		t.Fatalf("slug pattern = %v", reqProps["slug"])
	}
	if reqProps["createdAt"].(map[string]any)["format"] != "date-time" {
		t.Fatalf("createdAt format = %v", reqProps["createdAt"])
	}
	if reqProps["payload"].(map[string]any)["format"] != "byte" {
		t.Fatalf("payload format = %v", reqProps["payload"])
	}
	if nonEmptyString(reqProps["timeout"].(map[string]any)["pattern"]) == "" {
		t.Fatalf("duration schema missing pattern: %v", reqProps["timeout"])
	}
	if tags := reqProps["tags"].(map[string]any); tags["type"] != "array" || tags["items"] == nil || tags["uniqueItems"] != true {
		t.Fatalf("tags array schema invalid: %v", tags)
	}
	if customResp := accountPost["responses"].(map[string]any)["499"].(map[string]any); nonEmptyString(customResp["description"]) == "" {
		t.Fatalf("custom 499 status response missing description: %v", customResp)
	}

	accountGet := pathOp(t, paths, "/tenants/{tenant}/accounts", "get")
	var tokenParam map[string]any
	for _, rawP := range accountGet["parameters"].([]any) {
		p := rawP.(map[string]any)
		if p["name"] == "token" {
			tokenParam = p["schema"].(map[string]any)
		}
	}
	if tokenParam == nil || tokenParam["pattern"] != `^tok_[a-z0-9]{8}$` || tokenParam["format"] != "token" {
		t.Fatalf("custom compatToken schema mismatch: %v", tokenParam)
	}

	// Deterministic byte-identical output across repeated calls and separate builds.
	for i := range 10 {
		again, err := web.Spec(app)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(specBytes, again) {
			t.Fatalf("Spec(app) call %d differed from first call", i)
		}
		rebuilt, err := web.Spec(buildCompatApp())
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(specBytes, rebuilt) {
			t.Fatalf("Spec(buildCompatApp()) run %d differed byte-for-byte", i)
		}
	}
}

func nonEmptyString(v any) string {
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return s
}

func pathOp(t *testing.T, paths map[string]any, path, method string) map[string]any {
	t.Helper()
	item, ok := paths[path].(map[string]any)
	if !ok {
		t.Fatalf("missing path %q", path)
	}
	op, ok := item[method].(map[string]any)
	if !ok {
		t.Fatalf("missing %s on %q", method, path)
	}
	return op
}

func extractPathParams(t *testing.T, pathKey string) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	for seg := range strings.SplitSeq(pathKey, "/") {
		if !strings.ContainsAny(seg, "{}") {
			continue
		}
		if !strings.HasPrefix(seg, "{") || !strings.HasSuffix(seg, "}") || len(seg) <= 2 {
			t.Fatalf("malformed path placeholder %q in %q", seg, pathKey)
		}
		name := seg[1 : len(seg)-1]
		if out[name] {
			t.Fatalf("duplicate path placeholder %q in %q", name, pathKey)
		}
		out[name] = true
	}
	return out
}

func validateSchema(t *testing.T, loc string, schema, compSchemas map[string]any) {
	t.Helper()
	if rawRef, hasRef := schema["$ref"]; hasRef {
		ref := nonEmptyString(rawRef)
		const prefix = "#/components/schemas/"
		name, ok := strings.CutPrefix(ref, prefix)
		if !ok || name == "" || compSchemas[name] == nil {
			t.Fatalf("%s has unresolved $ref %q", loc, ref)
		}
	}
	if schema["type"] == "array" {
		items, ok := schema["items"].(map[string]any)
		if !ok {
			t.Fatalf("%s array schema missing items object: %#v", loc, schema)
		}
		validateSchema(t, loc+".items", items, compSchemas)
	} else if rawItems, hasItems := schema["items"]; hasItems {
		items, ok := rawItems.(map[string]any)
		if !ok {
			t.Fatalf("%s items is not an object: %#v", loc, rawItems)
		}
		validateSchema(t, loc+".items", items, compSchemas)
	}

	if rawPattern, hasPattern := schema["pattern"]; hasPattern {
		pattern := nonEmptyString(rawPattern)
		if pattern == "" {
			t.Fatalf("%s has empty pattern", loc)
		}
		if _, err := regexp.Compile(pattern); err != nil {
			t.Fatalf("%s has invalid regex pattern %q: %v", loc, pattern, err)
		}
	}
	if rawFormat, hasFormat := schema["format"]; hasFormat {
		if nonEmptyString(rawFormat) == "" {
			t.Fatalf("%s has empty format", loc)
		}
	}
	if rawUnique, hasUnique := schema["uniqueItems"]; hasUnique {
		if _, ok := rawUnique.(bool); !ok {
			t.Fatalf("%s uniqueItems must be boolean, got %T", loc, rawUnique)
		}
	}
	if rawEnum, hasEnum := schema["enum"]; hasEnum {
		list, ok := rawEnum.([]any)
		if !ok || len(list) == 0 {
			t.Fatalf("%s enum must be a non-empty array", loc)
		}
	}
	if rawReq, hasReq := schema["required"]; hasReq {
		list, ok := rawReq.([]any)
		if !ok {
			t.Fatalf("%s required must be an array", loc)
		}
		seen := map[string]bool{}
		for _, item := range list {
			s := nonEmptyString(item)
			if s == "" || seen[s] {
				t.Fatalf("%s required has invalid/duplicate entry %#v", loc, item)
			}
			seen[s] = true
		}
	}
	for _, boundKey := range []string{"minLength", "maxLength", "minItems", "maxItems"} {
		if rawVal, ok := schema[boundKey]; ok {
			n, isNum := rawVal.(float64)
			if !isNum || n < 0 {
				t.Fatalf("%s %s invalid: %#v", loc, boundKey, rawVal)
			}
		}
	}
	for _, boundKey := range []string{"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum"} {
		if rawVal, ok := schema[boundKey]; ok {
			if _, isNum := rawVal.(float64); !isNum {
				t.Fatalf("%s %s invalid: %#v", loc, boundKey, rawVal)
			}
		}
	}

	if rawProps, ok := schema["properties"]; ok {
		props, ok := rawProps.(map[string]any)
		if !ok {
			t.Fatalf("%s properties is not an object", loc)
		}
		for k, v := range props {
			child, ok := v.(map[string]any)
			if !ok {
				t.Fatalf("%s.properties.%s is not an object", loc, k)
			}
			validateSchema(t, loc+".properties."+k, child, compSchemas)
		}
	}
	if rawAdd, ok := schema["additionalProperties"]; ok {
		if add, isObj := rawAdd.(map[string]any); isObj {
			validateSchema(t, loc+".additionalProperties", add, compSchemas)
		}
	}
	for _, comb := range []string{"oneOf", "anyOf", "allOf"} {
		if rawList, ok := schema[comb]; ok {
			list, ok := rawList.([]any)
			if !ok {
				t.Fatalf("%s %s is not an array", loc, comb)
			}
			for i, item := range list {
				child, ok := item.(map[string]any)
				if !ok {
					t.Fatalf("%s.%s[%d] is not an object", loc, comb, i)
				}
				validateSchema(t, loc+"."+comb+"["+strconv.Itoa(i)+"]", child, compSchemas)
			}
		}
	}
	if rawDefs, ok := schema["$defs"]; ok {
		defs, ok := rawDefs.(map[string]any)
		if !ok {
			t.Fatalf("%s $defs is not an object", loc)
		}
		for k, v := range defs {
			child, ok := v.(map[string]any)
			if !ok {
				t.Fatalf("%s.$defs.%s is not an object", loc, k)
			}
			validateSchema(t, loc+".$defs."+k, child, compSchemas)
		}
	}
}
