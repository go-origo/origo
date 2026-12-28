package mail

import (
	"context"
	"embed"
	"errors"
	"fmt"
	htmltmpl "html/template"
	"io"
	"io/fs"
	"path"
	"slices"
	"strings"
	"sync"
	texttmpl "text/template"
	"text/template/parse"

	"github.com/go-origo/origo"
)

// components holds mail::layout and the components, adapted from Laravel for Go
// (MIT license, see views/LICENSE).
//
//go:embed views/*.html views/LICENSE
var components embed.FS

const (
	componentPrefix = "mail::"
	// overrideDir is where an app replaces a component with a file of its own.
	overrideDir = "vendor/mail/"
)

// Rendered holds the HTML and/or plain-text bodies produced by Render or RenderFS.
type Rendered struct {
	HTML string
	Text string
}

type templateSet struct {
	html map[string]htmlView
	text map[string]*texttmpl.Template

	bindOnce sync.Once
	config   viewConfig
}

// htmlView is a view compiled twice, since isText is a constant of each.
type htmlView struct {
	html *htmltmpl.Template
	text *htmltmpl.Template
}

// viewConfig is what the function config returns to templates.
type viewConfig struct {
	App  origo.AppConfig
	Mail struct{ LogoURL string }
}

// library is the parsed files of one kind, HTML or text, by template name.
type library map[string]*templateFile

type templateFile struct {
	path  string        // empty for a component of this package
	trees []*parse.Tree // of the file and of its {{define}} blocks
	refs  []string      // the templates it includes
}

// compileTemplates walks fsys once and precompiles .html/.gohtml (with
// html/template) and .txt/.gotxt (with text/template) templates keyed by their
// slash-separated path without extension.
func compileTemplates(fsys fs.FS) (*templateSet, error) {
	if fsys == nil {
		return nil, nil
	}
	ts := &templateSet{html: map[string]htmlView{}, text: map[string]*texttmpl.Template{}}
	if err := ts.compile(fsys); err != nil {
		return nil, fail(ErrTemplate, "", "templates", err.Error(), err)
	}
	return ts, nil
}

func (ts *templateSet) compile(fsys fs.FS) error {
	html, text := library{}, library{}
	views, err := fs.Sub(components, "views")
	if err != nil {
		return err
	}
	if err := walkTemplates(views, func(name, p string, lib library) error {
		name = componentPrefix + name
		f, err := parseTemplate(views, name, p)
		lib[name] = f
		return err
	}, html, text); err != nil {
		return err
	}
	if err := walkTemplates(fsys, func(name, p string, lib library) error {
		if component, ok := strings.CutPrefix(name, overrideDir); ok {
			name = componentPrefix + component
			if lib[name] == nil {
				return fmt.Errorf("%s replaces %s, which is not a mail component", p, name)
			}
		}
		if other := lib[name]; other != nil && other.path != "" {
			return fmt.Errorf("duplicate template %q: %s and %s", name, other.path, p)
		}
		f, err := parseTemplate(fsys, name, p)
		if err != nil {
			return fmt.Errorf("parse template %q: %w", p, err)
		}
		f.path = p
		lib[name] = f
		return nil
	}, html, text); err != nil {
		return err
	}
	for name := range html {
		trees := html.trees(name)
		var v htmlView
		if v.html, err = ts.newHTML(name, trees, false); err != nil {
			return err
		}
		if v.text, err = ts.newHTML(name, trees, true); err != nil {
			return err
		}
		ts.html[name] = v
	}
	for name := range text {
		if ts.text[name], err = ts.newText(name, text.trees(name)); err != nil {
			return err
		}
	}
	return nil
}

func walkTemplates(fsys fs.FS, add func(name, p string, lib library) error, html, text library) error {
	return fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		ext := path.Ext(p)
		name := strings.TrimSuffix(p, ext)
		switch strings.ToLower(ext) {
		case ".html", ".gohtml":
			return add(name, p, html)
		case ".txt", ".gotxt":
			return add(name, p, text)
		}
		return nil
	})
}

// parseTemplate parses an HTML file with text/template too: html/template escapes a
// tree only when it executes.
func parseTemplate(fsys fs.FS, name, p string) (*templateFile, error) {
	source, err := fs.ReadFile(fsys, p)
	if err != nil {
		return nil, err
	}
	stubs := (&templateSet{}).funcs(false)
	stubs["render"] = func(string, any) string { return "" }
	t, err := texttmpl.New(name).Funcs(stubs).Parse(string(source))
	if err != nil {
		return nil, err
	}
	f := &templateFile{}
	for _, t := range t.Templates() {
		f.trees = append(f.trees, t.Tree)
		f.refs = includes(f.refs, t.Root)
	}
	return f, nil
}

// includes appends the names that node passes to {{template}} and to render.
func includes(refs []string, node parse.Node) []string {
	branch := func(n *parse.BranchNode) {
		refs = includes(refs, n.Pipe)
		refs = includes(refs, n.List)
		refs = includes(refs, n.ElseList)
	}
	switch n := node.(type) {
	case *parse.ListNode:
		if n != nil {
			for _, child := range n.Nodes {
				refs = includes(refs, child)
			}
		}
	case *parse.IfNode:
		branch(&n.BranchNode)
	case *parse.RangeNode:
		branch(&n.BranchNode)
	case *parse.WithNode:
		branch(&n.BranchNode)
	case *parse.TemplateNode:
		refs = includes(append(refs, n.Name), n.Pipe)
	case *parse.ActionNode:
		refs = includes(refs, n.Pipe)
	case *parse.PipeNode:
		if n != nil {
			for _, cmd := range n.Cmds {
				refs = includes(refs, cmd)
			}
		}
	case *parse.CommandNode:
		if len(n.Args) > 1 {
			fn, _ := n.Args[0].(*parse.IdentifierNode)
			name, _ := n.Args[1].(*parse.StringNode)
			if fn != nil && fn.Ident == "render" && name != nil {
				refs = append(refs, name.Text)
			}
		}
		for _, arg := range n.Args {
			refs = includes(refs, arg)
		}
	}
	return refs
}

// collect adds the trees of the file name to trees, by template name, after those of the
// files it includes, so that a file replaces the blocks of its layout, also with an empty
// one, and never those of another view.
func (l library) collect(name string, trees map[string]*parse.Tree, seen map[string]bool) {
	f := l[name]
	if f == nil || seen[name] {
		return
	}
	seen[name] = true
	for _, ref := range f.refs {
		l.collect(ref, trees, seen)
	}
	for _, tree := range f.trees {
		trees[tree.Name] = tree
	}
}

func (l library) trees(name string) map[string]*parse.Tree {
	trees := map[string]*parse.Tree{}
	l.collect(name, trees, map[string]bool{})
	return trees
}

func (ts *templateSet) newHTML(name string, trees map[string]*parse.Tree, isText bool) (*htmltmpl.Template, error) {
	t := htmltmpl.New(name)
	funcs := ts.funcs(isText)
	funcs["render"] = func(name string, data any) (htmltmpl.HTML, error) {
		var b strings.Builder
		err := t.ExecuteTemplate(&b, name, data)
		return htmltmpl.HTML(b.String()), err //nolint:gosec // the output of html/template, already escaped
	}
	t.Funcs(funcs)
	for name, tree := range trees {
		if _, err := t.AddParseTree(name, tree.Copy()); err != nil {
			return nil, err
		}
	}
	return t, nil
}

func (ts *templateSet) newText(name string, trees map[string]*parse.Tree) (*texttmpl.Template, error) {
	t := texttmpl.New(name)
	funcs := ts.funcs(true)
	funcs["render"] = func(name string, data any) (string, error) {
		var b strings.Builder
		err := t.ExecuteTemplate(&b, name, data)
		return b.String(), err
	}
	t.Funcs(funcs)
	for name, tree := range trees {
		if _, err := t.AddParseTree(name, tree); err != nil {
			return nil, err
		}
	}
	return t, nil
}

func (ts *templateSet) funcs(isText bool) htmltmpl.FuncMap {
	return htmltmpl.FuncMap{
		"dict":   dict,
		"isText": func() bool { return isText },
		"mso":    mso,
		"config": func() viewConfig { return ts.config },
	}
}

// dict returns a map of the names and values given in pairs, for a component that takes
// more than one value.
func dict(pairs ...any) (map[string]any, error) {
	if len(pairs)%2 != 0 {
		return nil, fmt.Errorf("dict takes names and values in pairs, but has %d arguments", len(pairs))
	}
	values := make(map[string]any, len(pairs)/2)
	for pair := range slices.Chunk(pairs, 2) {
		name, ok := pair[0].(string)
		if !ok {
			return nil, fmt.Errorf("dict takes a string as a name, not %T", pair[0])
		}
		values[name] = pair[1]
	}
	return values, nil
}

// mso returns markup that only Outlook on Windows shows.
func mso(markup string) htmltmpl.HTML {
	return htmltmpl.HTML("<!--[if mso]>" + markup + "<![endif]-->") //nolint:gosec // documented as unescaped, for literals of the template
}

// viewsOf returns the templates of the app that ctx, already accepted by module.From,
// belongs to.
func (st *state) viewsOf(ctx context.Context) *templateSet {
	if ts := st.templates; ts != nil {
		ts.bindOnce.Do(func() {
			ts.config.App, _ = origo.AppOf(ctx)
			ts.config.Mail.LogoURL = st.logoURL
		})
	}
	return st.templates
}

func cleanName(name string) string { return strings.TrimPrefix(path.Clean("/"+name), "/") }

func (ts *templateSet) render(name string, data any) (Rendered, error) {
	if ts == nil {
		return Rendered{}, errNoTemplates()
	}
	ht, hasHTML := ts.html[cleanName(name)]
	tt, hasText := ts.text[cleanName(name)]
	if !hasHTML && !hasText {
		return Rendered{}, fail(ErrTemplate, "", "render", fmt.Sprintf("template %q not found", name), nil)
	}
	var out Rendered
	var err error
	if hasHTML {
		if out.HTML, err = execute(ht.html, "HTML", name, data); err != nil {
			return Rendered{}, err
		}
	}
	if hasText {
		if out.Text, err = execute(tt, "text", name, data); err != nil {
			return Rendered{}, err
		}
	}
	return out, nil
}

// renderBodies replaces the View, TextView and Data of msg with the bodies they render,
// and fills in a text body for one with only HTML.
func (st *state) renderBodies(ctx context.Context, msg *Message) error {
	view, textView, data := msg.View, msg.TextView, msg.Data
	msg.View, msg.TextView, msg.Data = "", "", nil
	if view != "" && msg.HTML != "" {
		return fail(ErrInvalidMessage, "", "validate", "message has both a View and HTML", nil)
	}
	ts := st.viewsOf(ctx)
	markup := msg.HTML
	if view != "" {
		if ts == nil {
			return errNoTemplates()
		}
		v, ok := ts.html[cleanName(view)]
		if !ok {
			return fail(ErrTemplate, "", "render", fmt.Sprintf("view %q not found: add %s.html to Config.Templates", view, cleanName(view)), nil)
		}
		var err error
		if msg.HTML, err = execute(v.html, "HTML", view, data); err != nil {
			return err
		}
		if msg.Text == "" && textView == "" {
			if markup, err = execute(v.text, "HTML", view, data); err != nil {
				return err
			}
		}
	}
	switch {
	case msg.Text != "":
	case textView != "":
		if ts == nil {
			return errNoTemplates()
		}
		t, ok := ts.text[cleanName(textView)]
		if !ok {
			return fail(ErrTemplate, "", "render", fmt.Sprintf("text view %q not found: add %s.txt to Config.Templates", textView, cleanName(textView)), nil)
		}
		text, err := execute(t, "text", textView, data)
		if err != nil {
			return err
		}
		msg.Text = strings.TrimSpace(text)
	default:
		msg.Text = textFromHTML(markup)
	}
	return nil
}

func errNoTemplates() error {
	return fail(ErrTemplate, "", "render", "Config.Templates is not configured", nil)
}

func execute(t interface {
	ExecuteTemplate(w io.Writer, name string, data any) error
}, kind, name string, data any) (string, error) {
	var b strings.Builder
	if err := t.ExecuteTemplate(&b, cleanName(name), data); err != nil {
		return "", fail(ErrTemplate, "", "render", fmt.Sprintf("execute %s template %q%s", kind, name, failedAt(err)), err)
	}
	return b.String(), nil
}

// failedAt says where a template failed, from the parts of err that quote only its
// source: the reason of an execution error can hold data.
func failedAt(err error) string {
	if e, ok := errors.AsType[*htmltmpl.Error](err); ok {
		return ": " + e.Error()
	}
	if at, _, ok := strings.Cut(err.Error(), ": executing "); ok {
		return " at " + strings.TrimPrefix(at, "template: ")
	}
	return ""
}

// Render executes the precompiled HTML and/or text templates named name from
// Config.Templates (for example "welcome" loads welcome.html and/or welcome.txt).
// A Message with a View needs no call of Render.
func Render(ctx context.Context, name string, data any) (Rendered, error) {
	st, err := module.From(ctx)
	if err != nil {
		return Rendered{}, err
	}
	return st.viewsOf(ctx).render(name, data)
}

// RenderFS compiles and executes the HTML and/or text templates named name from
// fsys without requiring Config.Templates.
func RenderFS(fsys fs.FS, name string, data any) (Rendered, error) {
	if fsys == nil {
		return Rendered{}, fail(ErrTemplate, "", "render", "template filesystem is nil", nil)
	}
	ts, err := compileTemplates(fsys)
	if err != nil {
		return Rendered{}, err
	}
	return ts.render(name, data)
}
