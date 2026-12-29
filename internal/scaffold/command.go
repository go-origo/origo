package scaffold

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
)

// Command describes a command to generate: its function, its types and the
// bindings shown in its test and in the registration code.
type Command struct {
	Package string // the package name, such as todos
	Import  string // the package's import path
	Func    string // the function, such as Complete
	Input   string
	Output  string
	Summary string // completes "// Func ...", without the final period
	// NewPackage marks the command as the first file of its package, which
	// then carries the package comment.
	NewPackage bool

	// Group is what its HTTP registration goes on.
	Group Group

	// Bindings, empty when the command is not bound to the channel. HTTP leaves out the
	// prefix of Group.
	HTTP, CLI, MCP, WS, GRPC string
}

// Group is the branch the HTTP commands of an app are registered on. The zero value
// is none: they go on the app itself, with their own path.
type Group struct {
	Name   string // the variable in routes.Register
	Prefix string // the prefix of its HTTP paths
}

// apiGroup is the one origo new writes, for the paths web.CORSConfig opens to other
// origins by default.
var apiGroup = Group{Name: "api", Prefix: "/api"}

// Bind is the registration of the command in routes.Register, such as
// api.HTTP("POST /todos/complete").CLI("todos complete").Doc(...).Command(todos.Complete).
// Without a group, or an HTTP binding, it goes on a, the app.
func (c Command) Bind() string {
	var b strings.Builder
	if c.HTTP != "" && c.Group.Name != "" {
		b.WriteString(c.Group.Name)
	} else {
		b.WriteString("a")
	}
	for _, x := range []struct{ method, address string }{
		{"HTTP", c.HTTP}, {"CLI", c.CLI}, {"MCP", c.MCP}, {"WS", c.WS}, {"GRPC", c.GRPC},
	} {
		if x.address != "" {
			fmt.Fprintf(&b, ".%s(%s)", x.method, strconv.Quote(x.address))
		}
	}
	fmt.Fprintf(&b, ".\n\t\tDoc(core.Doc{Summary: %s}).\n\t\tCommand(%s.%s)", strconv.Quote(sentence(c.Summary)), c.Package, c.Func)
	return b.String()
}

// TestBind is the registration in the generated test, which has no group, so the
// path is the whole one, and serves only the channels origotest drives: Call, HTTP,
// CLI and MCP.
func (c Command) TestBind() string {
	test := Command{Package: c.Package, Func: c.Func, Summary: c.Summary, CLI: c.CLI, MCP: c.MCP}
	if method, path, ok := strings.Cut(c.HTTP, " "); ok {
		test.HTTP = method + " " + c.Group.Prefix + path
	}
	return test.Bind()
}

func sentence(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// commandFiles adds the command's source file and its parity test, both named
// after the function, under dir.
func (c Command) commandFiles(p *Plan, dir string) error {
	data := struct {
		Command
		HTTP, CLI, MCP, GRPC bool
	}{Command: c, HTTP: c.HTTP != "", CLI: c.CLI != "", MCP: c.MCP != "", GRPC: c.GRPC != ""}
	base := dir + "/" + Snake(c.Func)
	for _, f := range []struct{ name, tmpl string }{
		{base + ".go", "command/command.go.tmpl"},
		{base + "_test.go", "command/command_test.go.tmpl"},
	} {
		name := f.name
		body, err := render(f.tmpl, data)
		if err != nil {
			return err
		}
		if err := p.Add(name, body); err != nil {
			return err
		}
	}
	return nil
}

func render(name string, data any) ([]byte, error) {
	var b bytes.Buffer
	if err := templates.ExecuteTemplate(&b, name, data); err != nil {
		return nil, fmt.Errorf("scaffold: %s: %w", name, err)
	}
	return b.Bytes(), nil
}
