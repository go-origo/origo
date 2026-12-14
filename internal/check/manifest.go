package check

import (
	"strconv"
	"strings"

	"github.com/go-origo/origo/internal/manifest"
)

// Manifest checks the commands of a built app, as manifest:dump describes them.
// Its findings are warnings: they fail only a strict check.
func Manifest(m *manifest.Manifest) []Diagnostic {
	var diags []Diagnostic
	warn := func(code string, c *manifest.Command, msg string) {
		file, lineText, _ := strings.Cut(c.At, ":")
		line, _ := strconv.Atoi(lineText)
		diags = append(diags, Diagnostic{Code: code, Severity: SeverityWarning, Tags: tagsOf[code], File: file, Line: line, Message: msg})
	}
	for _, c := range m.Commands {
		undocumented := c.Summary == "" && c.Description == ""
		if b, ok := c.Bindings["mcp"]; ok && undocumented {
			warn(CodeMCPDescription, c, "MCP tool "+strconv.Quote(b.Address)+" has no description, so models cannot tell when to call it: add Doc(core.Doc{Summary: ...})")
		}
		if b, ok := c.Bindings["http"]; ok && c.Summary == "" && !c.Raw {
			warn(CodeHTTPSummary, c, "HTTP operation "+strconv.Quote(b.String())+" has no summary in the OpenAPI document: add Doc(core.Doc{Summary: ...})")
		}
	}
	return diags
}
