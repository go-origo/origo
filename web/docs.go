package web

import (
	"bytes"
	"html/template"
	"net/http"
)

const (
	defaultDocsPath         = "/docs"
	defaultDocsTitle        = "API Documentation"
	defaultSwaggerBundleURL = "https://unpkg.com/swagger-ui-dist@5/swagger-ui-bundle.js"
	defaultSwaggerCSSURL    = "https://unpkg.com/swagger-ui-dist@5/swagger-ui.css"
)

// DocsInfo passes resolved OpenAPI metadata to a DocsRenderer during Build.
type DocsInfo struct {
	Title   string // OpenAPI title, or "API Documentation" when empty
	SpecURL string // registered OpenAPI JSON path, or "" when OpenAPI route is disabled
	Spec    []byte // copy of the serialized OpenAPI 3.1.0 JSON document
}

// DocsRenderer builds the HTTP handler that serves an OpenAPI documentation UI or custom parser.
type DocsRenderer func(info DocsInfo) http.Handler

// DocsConfig enables an optional OpenAPI documentation route on the HTTP channel.
type DocsConfig struct {
	Path     string       // route path; defaults to "/docs"
	Renderer DocsRenderer // defaults to SwaggerUI()
}

// SwaggerConfig customizes the assets and page title used by SwaggerUI.
type SwaggerConfig struct {
	BundleURL string // defaults to unpkg swagger-ui-dist@5 bundle JS
	CSSURL    string // defaults to unpkg swagger-ui-dist@5 CSS
	Title     string // overrides DocsInfo.Title when non-empty
}

type swaggerData struct {
	Title     string
	CSSURL    string
	BundleURL string
	SpecURL   string
	SpecJSON  string
}

var swaggerTmpl = template.Must(template.New("swagger").Parse(`<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>{{.Title}}</title>
  <link rel="stylesheet" href="{{.CSSURL}}">
</head>
<body>
  <div id="swagger-ui"></div>
  <script src="{{.BundleURL}}"></script>
  <script>
    window.onload = function () {
      window.ui = SwaggerUIBundle({
        {{- if .SpecURL}}
        url: {{.SpecURL}},
        {{- else if .SpecJSON}}
        spec: JSON.parse({{.SpecJSON}}),
        {{- else}}
        url: "",
        {{- end}}
        dom_id: "#swagger-ui",
        deepLinking: true,
        presets: [
          SwaggerUIBundle.presets.apis
        ]
      });
    };
  </script>
</body>
</html>
`))

// SwaggerUI returns a DocsRenderer that serves classic Swagger UI for the app's OpenAPI document.
func SwaggerUI(cfg ...SwaggerConfig) DocsRenderer {
	var opt SwaggerConfig
	if len(cfg) > 0 {
		opt = cfg[0]
	}
	if opt.BundleURL == "" {
		opt.BundleURL = defaultSwaggerBundleURL
	}
	if opt.CSSURL == "" {
		opt.CSSURL = defaultSwaggerCSSURL
	}
	return func(info DocsInfo) http.Handler {
		title := opt.Title
		if title == "" {
			title = info.Title
		}
		if title == "" {
			title = defaultDocsTitle
		}
		data := swaggerData{
			Title:     title,
			CSSURL:    opt.CSSURL,
			BundleURL: opt.BundleURL,
			SpecURL:   info.SpecURL,
		}
		if info.SpecURL == "" && len(info.Spec) > 0 {
			data.SpecJSON = string(info.Spec)
		}
		var buf bytes.Buffer
		if err := swaggerTmpl.Execute(&buf, data); err != nil {
			return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			})
		}
		body := buf.Bytes()
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			if r.Method != http.MethodHead {
				_, _ = w.Write(body)
			}
		})
	}
}
