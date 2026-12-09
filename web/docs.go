package web

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json/jsontext"
	"html"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

const (
	defaultDocsPath               = "/docs"
	defaultDocsTitle              = "API Documentation"
	defaultSwaggerBundleURL       = "https://unpkg.com/swagger-ui-dist@5.21.0/swagger-ui-bundle.js"
	defaultSwaggerBundleIntegrity = "sha384-sVLSl7HyCV1nd7RZmv/iLgSAiKQD9VfnzE0//SWrbZUtoVy2sPhQuAHF5hNCpDp7"
	defaultSwaggerCSSIntegrity    = "sha384-WoOxtFhjrhn23jYeguEcSJkYdgSIer0UxZkoMKKEqROW+TDEmHEPwckfxWmZXSIw"
	defaultSwaggerCSSURL          = "https://unpkg.com/swagger-ui-dist@5.21.0/swagger-ui.css"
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
// A non-nil value turns the route on; the zero value serves Swagger UI at "/docs":
//
//	web.New(web.Config{Docs: &web.DocsConfig{}})
type DocsConfig struct {
	Path     string       // route path; defaults to "/docs"
	Renderer DocsRenderer // defaults to SwaggerUI()
}

// SwaggerConfig customizes the assets and page title used by SwaggerUI.
type SwaggerConfig struct {
	BundleURL       string // defaults to unpkg swagger-ui-dist@5.21.0 bundle JS
	CSSURL          string // defaults to unpkg swagger-ui-dist@5.21.0 CSS
	BundleIntegrity string // Subresource Integrity hash of BundleURL; defaults to the hash of the built-in bundle
	CSSIntegrity    string // Subresource Integrity hash of CSSURL; defaults to the hash of the built-in stylesheet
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

// renderSwaggerPage writes the Swagger UI HTML directly without html/template so the
// Go linker can retain method dead-code elimination across binaries that import web.
func renderSwaggerPage(data swaggerData) []byte {
	var buf bytes.Buffer
	buf.WriteString("<!doctype html>\n<html lang=\"en\">\n<head>\n  <meta charset=\"utf-8\">\n  <meta name=\"viewport\" content=\"width=device-width, initial-scale=1\">\n  <title>")
	buf.WriteString(html.EscapeString(data.Title))
	buf.WriteString("</title>\n  <link rel=\"stylesheet\" href=\"")
	buf.WriteString(html.EscapeString(data.CSSURL))
	buf.WriteByte('"')
	if data.CSSIntegrity != "" {
		buf.WriteString(" integrity=\"")
		buf.WriteString(html.EscapeString(data.CSSIntegrity))
		buf.WriteString("\" crossorigin=\"anonymous\"")
	}
	buf.WriteString(">\n</head>\n<body>\n  <div id=\"swagger-ui\"></div>\n  <script src=\"")
	buf.WriteString(html.EscapeString(data.BundleURL))
	buf.WriteByte('"')
	if data.BundleIntegrity != "" {
		buf.WriteString(" integrity=\"")
		buf.WriteString(html.EscapeString(data.BundleIntegrity))
		buf.WriteString("\" crossorigin=\"anonymous\"")
	}
	buf.WriteString("></script>\n  <script>\n    window.onload = function () {\n      window.ui = SwaggerUIBundle({\n")
	switch {
	case data.SpecURL != "":
		buf.WriteString("        url: ")
		writeJSString(&buf, data.SpecURL)
		buf.WriteString(",\n")
	case data.SpecJSON != "":
		buf.WriteString("        spec: JSON.parse(")
		writeJSString(&buf, data.SpecJSON)
		buf.WriteString("),\n")
	default:
		buf.WriteString("        url: \"\",\n")
	}
	buf.WriteString("        dom_id: \"#swagger-ui\",\n        deepLinking: true,\n        presets: [\n          SwaggerUIBundle.presets.apis\n        ]\n      });\n    };\n  </script>\n</body>\n</html>\n")
	return buf.Bytes()
}

func writeJSString(buf *bytes.Buffer, s string) {
	var tmp bytes.Buffer
	enc := jsontext.NewEncoder(&tmp,
		jsontext.EscapeForHTML(true),
		jsontext.EscapeForJS(true),
		jsontext.AllowInvalidUTF8(true),
	)
	_ = enc.WriteToken(jsontext.String(s))
	buf.Write(bytes.TrimSuffix(tmp.Bytes(), []byte("\n")))
}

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
	if opt.BundleURL == defaultSwaggerBundleURL && opt.BundleIntegrity == "" {
		opt.BundleIntegrity = defaultSwaggerBundleIntegrity
	}
	if opt.CSSURL == defaultSwaggerCSSURL && opt.CSSIntegrity == "" {
		opt.CSSIntegrity = defaultSwaggerCSSIntegrity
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
		body := renderSwaggerPage(data)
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
