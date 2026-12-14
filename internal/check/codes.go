// Package check finds mistakes in origo applications: statically, by type-checking
// their source (Analyze, which origo-check and origo check run), and from the
// manifest of a built app (Manifest). Each finding has a stable Code that tools and
// CI filters can rely on, a Severity and Tags.
package check

// Severity says whether a finding fails a check.
type Severity string

const (
	// SeverityError is a mistake: the app fails, misbehaves or deadlocks.
	SeverityError Severity = "error"
	// SeverityWarning is a gap, such as a missing description, that fails only a
	// strict check.
	SeverityWarning Severity = "warning"
)

// The codes of the findings. A code never changes meaning once released.
const (
	CodeUnregistered     = "unregistered-command" // exported command function no route registers
	CodeUnclosedChain    = "unclosed-chain"       // registration chain without Command, Stream, Branch or Handler
	CodeDiscardedBranch  = "discarded-branch"     // .Branch() result dropped
	CodeResultIdentity   = "result-identity"      // core.Result returned as error (Go 1.27.4)
	CodeReentrantHook    = "reentrant-hook"       // Build, Commands or web.Spec inside OnBuild/OnOpenAPI
	CodeModel            = "db-model"             // misspelled column or relationship, or an invalid model type
	CodeDiscardedBuilder = "discarded-builder"    // db.Builder or model.Builder modifier result dropped
	CodeRawSQL           = "raw-sql"              // db.Raw SQL that is not a constant
	CodeBackgroundCtx    = "background-ctx"       // context.Background passed where a module is read from ctx
	CodeVet              = "vet"                  // a go vet finding; its analyzer is a tag
	CodeMCPDescription   = "mcp-description"      // MCP tool without a summary or description
	CodeHTTPSummary      = "http-summary"         // HTTP operation without a summary
)

// tagsOf groups codes for --tag filters.
var tagsOf = map[string][]string{
	CodeUnregistered:     {"routes"},
	CodeUnclosedChain:    {"routes"},
	CodeDiscardedBranch:  {"routes"},
	CodeResultIdentity:   {"errors"},
	CodeReentrantHook:    {"routes"},
	CodeModel:            {"db"},
	CodeDiscardedBuilder: {"db"},
	CodeRawSQL:           {"db", "security"},
	CodeBackgroundCtx:    {"ctx"},
	CodeVet:              {"vet"},
	CodeMCPDescription:   {"mcp", "docs"},
	CodeHTTPSummary:      {"http", "docs"},
}
