package mail

import (
	"cmp"
	"context"
	"embed"
	"errors"
	"fmt"
	htmltmpl "html/template"
	"io"
	"io/fs"
	"iter"
	"maps"
	"net/url"
	"path"
	"regexp"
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
	// maxRenderDepth limits how deep calls of the function render nest.
	maxRenderDepth = 100
)

// Rendered holds the HTML and/or plain-text bodies produced by Render or RenderFS.
type Rendered struct {
	HTML string
	Text string
}

type templateSet struct {
	html map[string]htmlView
	text map[string]*view

	bindOnce sync.Once
	config   viewConfig
}

// htmlView is a view compiled twice, since isText is a constant of each.
type htmlView struct {
	html *view
	text *view
}

// view is a compiled template. An execution has an instance to itself, whose function
// render counts how deep its calls nest.
type view struct {
	build func() (executor, error)
	idle  sync.Pool
}

type executor interface {
	Execute(w io.Writer, data any) error
}

func newView(build func() (executor, error)) (*view, error) {
	t, err := build()
	if err != nil {
		return nil, err
	}
	v := &view{build: build}
	v.idle.Put(t)
	return v, nil
}

func (v *view) execute(w io.Writer, data any) error {
	t, ok := v.idle.Get().(executor)
	if !ok {
		var err error
		if t, err = v.build(); err != nil {
			return err
		}
	}
	defer v.idle.Put(t)
	return t.Execute(w, data)
}

// viewConfig is what the function config returns to templates.
type viewConfig struct {
	App  origo.AppConfig
	Mail struct{ LogoURL, Lang string }
}

// library is the parsed files of one kind, HTML or text, by the name that includes them.
type library map[string]*templateFile

type templateFile struct {
	name   string // the path without its extension, or a component such as mail::button
	path   string // empty for a component of this package
	root   *parse.Tree
	blocks map[string]*parse.Tree // of its {{define}} and {{block}}
	refs   []reference
	slots  []string // the blocks that a component leaves to the view, such as content
}

// reference is a {{template}} or a render of name in a block of a file, or in its root.
type reference struct{ block, name string }

// id names the root template of f. Its extension keeps it apart from a block of f named
// as the file.
func (f *templateFile) id() string { return cmp.Or(f.path, f.name) }

// viewFiles is a view with the files it includes.
type viewFiles struct {
	files  []*templateFile
	blocks map[string]*parse.Tree
	owners map[string]*templateFile // the first file to define each block
}

// compileTemplates walks fsys once and precompiles .html/.gohtml (with
// html/template) and .txt/.gotxt (with text/template) templates keyed by their
// slash-separated path without extension.
func compileTemplates(fsys fs.FS) (*templateSet, error) {
	if fsys == nil {
		return nil, nil
	}
	ts := &templateSet{html: map[string]htmlView{}, text: map[string]*view{}}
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
		f, err := parseTemplate(views, p, &templateFile{name: name})
		if err != nil {
			return err
		}
		for _, ref := range f.refs {
			if !strings.HasPrefix(ref.name, componentPrefix) {
				f.slots = append(f.slots, ref.name)
			}
		}
		lib[name] = f
		return nil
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
		other := lib[name]
		if other != nil && other.path != "" {
			return fmt.Errorf("duplicate template %q: %s and %s", name, other.path, p)
		}
		f, err := parseTemplate(fsys, p, &templateFile{name: name, path: p})
		if err != nil {
			return fmt.Errorf("parse template %q: %w", p, err)
		}
		if other != nil {
			f.slots = other.slots
		}
		lib[name] = f
		return nil
	}, html, text); err != nil {
		return err
	}
	for _, lib := range []library{html, text} {
		if err := lib.checkIncludes(); err != nil {
			return err
		}
	}
	for _, name := range slices.Sorted(maps.Keys(html)) {
		trees, err := html.trees(name)
		if err != nil {
			return err
		}
		var v htmlView
		if v.html, err = newView(ts.htmlBuilder(html[name].id(), trees, false)); err != nil {
			return err
		}
		if v.text, err = newView(ts.htmlBuilder(html[name].id(), trees, true)); err != nil {
			return err
		}
		ts.html[name] = v
	}
	for _, name := range slices.Sorted(maps.Keys(text)) {
		trees, err := text.trees(name)
		if err != nil {
			return err
		}
		if ts.text[name], err = newView(ts.textBuilder(text[name].id(), trees)); err != nil {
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
		if lib := libraryOf(p, html, text); lib != nil {
			return add(strings.TrimSuffix(p, path.Ext(p)), p, lib)
		}
		return nil
	})
}

// libraryOf returns html or text by the extension of p, or nil for another file.
func libraryOf(p string, html, text library) library {
	switch strings.ToLower(path.Ext(p)) {
	case ".html", ".gohtml":
		return html
	case ".txt", ".gotxt":
		return text
	}
	return nil
}

// parseTemplate fills in f from the file p, an HTML one with text/template too:
// html/template escapes a tree only when it executes.
func parseTemplate(fsys fs.FS, p string, f *templateFile) (*templateFile, error) {
	source, err := fs.ReadFile(fsys, p)
	if err != nil {
		return nil, err
	}
	stubs := (&templateSet{}).funcs(false)
	stubs["render"] = func(string, any) string { return "" }
	t, err := texttmpl.New(f.id()).Funcs(stubs).Parse(string(source))
	if err != nil {
		return nil, err
	}
	f.root, f.blocks = t.Tree, map[string]*parse.Tree{}
	for _, t := range t.Templates() {
		if t.Name() != f.id() {
			f.blocks[t.Name()] = t.Tree
		}
	}
	add := func(block string, tree *parse.Tree) {
		for _, name := range includes(nil, tree.Root) {
			f.refs = append(f.refs, reference{block, name})
		}
	}
	add("", f.root)
	for _, block := range slices.Sorted(maps.Keys(f.blocks)) {
		add(block, f.blocks[block])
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

// collect adds the blocks of f to v after those of the files it includes, so that a file
// replaces the blocks of its layout, also with an empty one, and never those of another
// view.
func (l library) collect(v *viewFiles, f *templateFile) {
	if slices.Contains(v.files, f) {
		return
	}
	v.files = append(v.files, f)
	for _, ref := range f.refs {
		if g := l[ref.name]; g != nil && f.blocks[ref.name] == nil && !slices.Contains(f.slots, ref.name) {
			l.collect(v, g)
		}
	}
	for name, tree := range f.blocks {
		v.blocks[name] = tree
		if v.owners[name] == nil {
			v.owners[name] = f
		}
	}
}

// trees returns the templates of the view name, by the names that include them.
func (l library) trees(name string) (map[string]*parse.Tree, error) {
	view, v := l[name], &viewFiles{blocks: map[string]*parse.Tree{}, owners: map[string]*templateFile{}}
	l.collect(v, view)
	if err := l.checkNames(v); err != nil {
		return nil, err
	}
	// A file may include itself by its file name, as html/template names it.
	trees := map[string]*parse.Tree{path.Base(view.id()): view.root}
	for _, f := range v.files {
		trees[f.name] = f.root
		trees[f.id()] = f.root
	}
	maps.Copy(trees, v.blocks)
	return trees, nil
}

// checkIncludes refuses a file that includes a name which no file, block or component has.
// A file that another one includes may be a layout, which leaves blocks to its views: only
// the views that no file includes must define them all.
func (l library) checkIncludes() error {
	included := map[*templateFile]bool{}
	for _, f := range l {
		for _, ref := range f.refs {
			if g := l[ref.name]; g != nil && g != f && f.blocks[ref.name] == nil {
				included[g] = true
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(l)) {
		view := l[name]
		trees, err := l.trees(name)
		if err != nil {
			return err
		}
		for _, f := range l.filesOf(view) {
			for _, ref := range f.refs {
				isComponent := strings.HasPrefix(ref.name, componentPrefix)
				if trees[ref.name] != nil || !isComponent && (included[view] || strings.HasPrefix(name, componentPrefix)) {
					continue
				}
				if f != view {
					return fmt.Errorf("%s does not define the block %q, which %s needs", view.id(), ref.name, f.id())
				}
				return fmt.Errorf("%s includes %q, but no file, block or component has this name", f.id(), ref.name)
			}
		}
	}
	return nil
}

// filesOf returns f and the files it includes.
func (l library) filesOf(f *templateFile) []*templateFile {
	v := &viewFiles{blocks: map[string]*parse.Tree{}, owners: map[string]*templateFile{}}
	l.collect(v, f)
	return v.files
}

// checkNames refuses a view that includes a file with the name of one of its blocks: the
// block would run instead, and a block that means to include that file would include
// itself without end. A file alone may use its own blocks as it likes.
func (l library) checkNames(v *viewFiles) error {
	for _, f := range v.files {
		for _, ref := range f.refs {
			file, owner := l[ref.name], v.owners[ref.name]
			if file == nil || owner == nil || strings.HasPrefix(ref.name, componentPrefix) || slices.Contains(f.slots, ref.name) {
				continue
			}
			if f.blocks[ref.name] == nil || ref.block == ref.name && file != f && len(v.files) > 1 {
				return fmt.Errorf("%s includes %q, which is both the file %s and a block of %s: rename the file or move it to a directory, such as partials/",
					f.id(), ref.name, file.path, owner.id())
			}
		}
	}
	return nil
}

func (ts *templateSet) htmlBuilder(id string, trees map[string]*parse.Tree, isText bool) func() (executor, error) {
	return func() (executor, error) {
		t := htmltmpl.New(id)
		render := renderer(t.ExecuteTemplate, func(name string) bool { return t.Lookup(name) != nil })
		funcs := ts.funcs(isText)
		funcs["render"] = func(name string, data any) (htmltmpl.HTML, error) {
			markup, err := render(name, data)
			return htmltmpl.HTML(markup), err //nolint:gosec // the output of html/template, already escaped
		}
		t.Funcs(funcs)
		for name, tree := range trees {
			if _, err := t.AddParseTree(name, tree.Copy()); err != nil {
				return nil, err
			}
		}
		return t.Lookup(id), nil
	}
}

func (ts *templateSet) textBuilder(id string, trees map[string]*parse.Tree) func() (executor, error) {
	return func() (executor, error) {
		t := texttmpl.New(id)
		funcs := ts.funcs(true)
		funcs["render"] = renderer(t.ExecuteTemplate, func(name string) bool { return t.Lookup(name) != nil })
		t.Funcs(funcs)
		for name, tree := range trees {
			if _, err := t.AddParseTree(name, tree); err != nil {
				return nil, err
			}
		}
		return t.Lookup(id), nil
	}
}

// renderer returns the function render of one instance of a view. The depth limit of
// text/template does not apply to it, since each call starts another execution: without
// one of its own, a block that renders itself overflows the stack, which ends the process.
func renderer(execute func(w io.Writer, name string, data any) error, defined func(name string) bool) func(string, any) (string, error) {
	depth := 0
	return func(name string, data any) (string, error) {
		if !defined(name) {
			return "", sourceError("no such template")
		}
		if depth == maxRenderDepth {
			return "", sourceError(fmt.Sprintf("render nests more than %d deep: does the block render itself?", maxRenderDepth))
		}
		depth++
		defer func() { depth-- }()
		var b strings.Builder
		if err := execute(&b, name, data); err != nil {
			return "", locatedError{err, failedAt(err)}
		}
		return b.String(), nil
	}
}

func (ts *templateSet) funcs(isText bool) htmltmpl.FuncMap {
	return htmltmpl.FuncMap{
		"dict":      dict,
		"buttonURL": buttonURL,
		"isText":    func() bool { return isText },
		"mso":       mso,
		"config":    func() viewConfig { return ts.config },
	}
}

// dict returns a map of the names and values given in pairs, for a component that takes
// more than one value.
func dict(pairs ...any) (map[string]any, error) {
	if len(pairs)%2 != 0 {
		return nil, sourceError("dict takes names and values in pairs, but the number of its arguments is odd")
	}
	values := make(map[string]any, len(pairs)/2)
	for pair := range slices.Chunk(pairs, 2) {
		name, ok := pair[0].(string)
		if !ok {
			return nil, sourceError(fmt.Sprintf("dict takes a string as a name, not %T", pair[0]))
		}
		values[name] = pair[1]
	}
	return values, nil
}

// languageTag matches a tag such as en or pt-BR.
var languageTag = regexp.MustCompile(`^[A-Za-z]{2,8}(-[A-Za-z0-9]{1,8})*$`)

// buttonURL returns the URL of a button. It fails instead of letting html/template replace
// the URL or a mail go out with a button that leads nowhere, and never quotes the URL.
func buttonURL(label, link any) (any, error) {
	if s := fmt.Sprint(label); label == nil || strings.TrimSpace(s) == "" {
		return nil, sourceError("the button has no Label")
	}
	if link == nil || fmt.Sprint(link) == "" {
		return nil, sourceError("the button has no URL")
	}
	if _, ok := link.(htmltmpl.URL); ok {
		return link, nil
	}
	u, err := url.Parse(fmt.Sprint(link))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https" || u.Host == "") && (u.Scheme != "mailto" || u.Opaque == "") {
		return nil, sourceError("the URL of the button is not a whole http, https or mailto URL: pass a link to an app as a template.URL of html/template")
	}
	return link, nil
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
			ts.config.Mail.LogoURL, ts.config.Mail.Lang = st.logoURL, st.lang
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
		return Rendered{}, notFound("template", name, ".html", maps.Keys(ts.html), maps.Keys(ts.text))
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
			return notFound("view", view, ".html", maps.Keys(ts.html))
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
			return notFound("text view", textView, ".txt", maps.Keys(ts.text))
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

// notFound says how to name the template meant, when names has one like it.
func notFound(kind, name, ext string, names ...iter.Seq[string]) error {
	clean := cleanName(name)
	if libraryOf(clean, library{}, library{}) != nil {
		clean = strings.TrimSuffix(clean, path.Ext(clean))
	}
	hint := fmt.Sprintf("add %s%s to Config.Templates (check its go:embed line)", clean, ext)
	var similar []string
	for _, seq := range names {
		similar = slices.AppendSeq(similar, seq)
	}
	slices.Sort(similar)
	if slices.Contains(similar, clean) {
		hint = fmt.Sprintf("leave out the extension: %q", clean)
	} else if i := slices.IndexFunc(similar, func(s string) bool { return path.Base(s) == path.Base(clean) }); i >= 0 {
		hint = fmt.Sprintf("did you mean %q?", similar[i])
	}
	return fail(ErrTemplate, "", "render", fmt.Sprintf("%s %q not found: %s", kind, name, hint), nil)
}

func execute(v *view, kind, name string, data any) (string, error) {
	var b strings.Builder
	if err := v.execute(&b, data); err != nil {
		return "", fail(ErrTemplate, "", "render", fmt.Sprintf("execute %s template %q%s", kind, name, failedAt(err)), err)
	}
	return b.String(), nil
}

// sourceError is an error of a template function that quotes none of its data.
type sourceError string

func (e sourceError) Error() string { return string(e) }

// locatedError is the failure of a block that render executed, with its failedAt.
type locatedError struct {
	error
	at string
}

func (e locatedError) Unwrap() error { return e.error }

// sourceReason matches the errors of text/template that quote only names and types.
var sourceReason = regexp.MustCompile(`^(can't evaluate field \S+ in type |nil pointer evaluating |\S+ is an unexported field of |template "[^"]*" not defined$|exceeded maximum template depth )`)

// failedAt says where and why a template failed, from the parts of err that quote only
// its source: any other reason of an execution error can hold data.
func failedAt(err error) string {
	if e, ok := errors.AsType[*htmltmpl.Error](err); ok {
		return ": " + e.Error()
	}
	if e, ok := errors.AsType[locatedError](err); ok {
		return e.at
	}
	position, rest, ok := strings.Cut(err.Error(), ": executing ")
	if !ok {
		return ""
	}
	at := " at " + strings.TrimPrefix(position, "template: ")
	_, rest, _ = strings.Cut(rest, " at <")
	source, reason, ok := strings.Cut(rest, ">: ")
	if !ok {
		return at
	}
	at += " <" + source + ">"
	if e, ok := errors.AsType[sourceError](err); ok {
		return at + ": " + e.Error()
	}
	if sourceReason.MatchString(reason) {
		return at + ": " + reason
	}
	return at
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
