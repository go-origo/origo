package auth

import (
	"maps"
	"reflect"
	"strings"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/openapi"
)

const bearerScheme = "bearer"

// describe adds to the OpenAPI document that commands with a user take a token, but for those
// behind RequirePassword. Which ones do is known from OnBuild, which runs first.
func describe[U any](app *core.App) {
	optional := map[string]bool{} // by "get /orders"
	app.OnBuild(func(cmd *core.Info) error {
		if _, ok := cmd.Value(passwordKey{}); ok {
			return nil
		}
		required := cmd.UsesExt("auth", reflect.TypeFor[U]())
		if required || takes(cmd.In, reflect.TypeFor[*U]()) {
			optional[strings.ToLower(cmd.Method("http"))+" "+cmd.Address("http")] = !required
		}
		return nil
	})
	app.OnOpenAPI(func(doc *openapi.Document) {
		used := false
		for path, methods := range doc.Paths {
			for method, op := range methods {
				guests, ok := optional[method+" "+path]
				if !ok {
					continue
				}
				used = true
				op.Security = append(op.Security, map[string][]string{bearerScheme: {}})
				if guests {
					op.Security = append(op.Security, map[string][]string{})
				}
			}
		}
		if used {
			schemes := maps.Clone(doc.Components.SecuritySchemes)
			if schemes == nil {
				schemes = map[string]openapi.SecurityScheme{}
			}
			schemes[bearerScheme] = openapi.SecurityScheme{Type: "http", Scheme: "bearer"}
			doc.Components.SecuritySchemes = schemes
		}
	})
}
