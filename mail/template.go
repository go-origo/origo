package mail

import (
	"bytes"
	"context"
	"fmt"
	htmltmpl "html/template"
	"io/fs"
	"path"
	"strings"
	texttmpl "text/template"
)

// Rendered holds the HTML and/or plain-text bodies produced by Render or RenderFS.
type Rendered struct {
	HTML string
	Text string
}

type templateSet struct {
	html map[string]*htmltmpl.Template
	text map[string]*texttmpl.Template
}

// compileTemplates walks fsys once and precompiles .html/.gohtml (with
// html/template) and .txt/.gotxt (with text/template) templates keyed by their
// slash-separated path without extension.
func compileTemplates(fsys fs.FS) (*templateSet, error) {
	if fsys == nil {
		return nil, nil
	}
	ts := &templateSet{
		html: map[string]*htmltmpl.Template{},
		text: map[string]*texttmpl.Template{},
	}
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		ext := strings.ToLower(path.Ext(p))
		name := strings.TrimSuffix(p, path.Ext(p))
		switch ext {
		case ".html", ".gohtml":
			if _, dup := ts.html[name]; dup {
				return fmt.Errorf("duplicate HTML template %q", name)
			}
			t, err := htmltmpl.ParseFS(fsys, p)
			if err != nil {
				return fmt.Errorf("parse HTML template %q: %w", p, err)
			}
			ts.html[name] = t
		case ".txt", ".gotxt":
			if _, dup := ts.text[name]; dup {
				return fmt.Errorf("duplicate text template %q", name)
			}
			t, err := texttmpl.ParseFS(fsys, p)
			if err != nil {
				return fmt.Errorf("parse text template %q: %w", p, err)
			}
			ts.text[name] = t
		}
		return nil
	})
	if err != nil {
		return nil, fail(ErrTemplate, "", "templates", err.Error(), err)
	}
	return ts, nil
}

func (ts *templateSet) render(name string, data any) (Rendered, error) {
	if ts == nil {
		return Rendered{}, fail(ErrTemplate, "", "render", "Config.Templates is not configured", nil)
	}
	clean := strings.TrimPrefix(path.Clean("/"+name), "/")
	ht := ts.html[clean]
	tt := ts.text[clean]
	if ht == nil && tt == nil {
		return Rendered{}, fail(ErrTemplate, "", "render", fmt.Sprintf("template %q not found", name), nil)
	}
	var out Rendered
	if ht != nil {
		var buf bytes.Buffer
		if err := ht.Execute(&buf, data); err != nil {
			return Rendered{}, fail(ErrTemplate, "", "render", fmt.Sprintf("execute HTML template %q", name), err)
		}
		out.HTML = buf.String()
	}
	if tt != nil {
		var buf bytes.Buffer
		if err := tt.Execute(&buf, data); err != nil {
			return Rendered{}, fail(ErrTemplate, "", "render", fmt.Sprintf("execute text template %q", name), err)
		}
		out.Text = buf.String()
	}
	return out, nil
}

// Render executes the precompiled HTML and/or text templates named name from
// Config.Templates (for example "welcome" loads welcome.html and/or welcome.txt).
func Render(ctx context.Context, name string, data any) (Rendered, error) {
	st, err := module.From(ctx)
	if err != nil {
		return Rendered{}, err
	}
	return st.templates.render(name, data)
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
