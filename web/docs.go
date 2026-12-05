package web

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

const (
	defaultDocsPath         = "/docs"
	defaultDocsTitle        = "API Documentation"
	defaultSwaggerBundleURL = "https://unpkg.com/swagger-ui-dist@5.21.0/swagger-ui-bundle.js"
	defaultSwaggerCSSURL    = "https://unpkg.com/swagger-ui-dist@5.21.0/swagger-ui.css"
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
	BundleURL       string // defaults to unpkg swagger-ui-dist@5.21.0 bundle JS
	CSSURL          string // defaults to unpkg swagger-ui-dist@5.21.0 CSS
	BundleIntegrity string // optional Subresource Integrity hash of BundleURL, such as "sha384-..."
	CSSIntegrity    string // optional Subresource Integrity hash of CSSURL
	Title           string // overrides DocsInfo.Title when non-empty
}

type swaggerData struct {
	Title           string
	CSSURL          string
	BundleURL       string
	CSSIntegrity    string
	BundleIntegrity string
	SpecURL         string
	SpecJSON        string
}

var swaggerTmpl = template.Must(template.New("swagger").Parse(`<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>{{.Title}}</title>
  <link rel="stylesheet" href="{{.CSSURL}}"{{if .CSSIntegrity}} integrity="{{.CSSIntegrity}}" crossorigin="anonymous"{{end}}>
</head>
<body>
  <div id="swagger-ui"></div>
  <script src="{{.BundleURL}}"{{if .BundleIntegrity}} integrity="{{.BundleIntegrity}}" crossorigin="anonymous"{{end}}></script>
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
			Title:           title,
			CSSURL:          opt.CSSURL,
			BundleURL:       opt.BundleURL,
			CSSIntegrity:    opt.CSSIntegrity,
			BundleIntegrity: opt.BundleIntegrity,
			SpecURL:         info.SpecURL,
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
		csp := swaggerCSP(body, opt.BundleURL, opt.CSSURL)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("Content-Security-Policy", csp)
			w.WriteHeader(http.StatusOK)
			if r.Method != http.MethodHead {
				_, _ = w.Write(body)
			}
		})
	}
}

// swaggerCSP allows the page's one inline script by its hash, and the assets only from their origins.
func swaggerCSP(page []byte, bundleURL, cssURL string) string {
	script := page
	if _, after, ok := bytes.Cut(page, []byte("<script>")); ok {
		script, _, _ = bytes.Cut(after, []byte("</script>"))
	}
	sum := sha256.Sum256(script)
	scripts := []string{"'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'", origin(bundleURL)}
	styles := []string{origin(cssURL), "'unsafe-inline'"} // Swagger UI sets inline styles
	images := []string{"'self'", "data:", origin(bundleURL), origin(cssURL)}
	return "default-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'self'" +
		"; script-src " + strings.Join(slices.Compact(scripts), " ") +
		"; style-src " + strings.Join(slices.Compact(styles), " ") +
		"; img-src " + strings.Join(slices.Compact(images), " ") +
		"; connect-src 'self'"
}

// origin is the CSP source of an asset URL: its scheme and host, or 'self' when relative.
func origin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "'self'"
	}
	if u.Scheme == "" {
		return u.Host // protocol-relative: CSP matches the page's scheme
	}
	return u.Scheme + "://" + u.Host
}
