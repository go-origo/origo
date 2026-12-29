package mail_test

import (
	"bytes"
	"context"
	"embed"
	"encoding/json/v2"
	"errors"
	"flag"
	htmltmpl "html/template"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/mail"
	"github.com/go-origo/origo/mail/mailtest"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
)

//go:embed testdata/views
var embedded embed.FS

var update = flag.Bool("update", false, "write the golden files")

type item struct {
	Name string
	Qty  int
}

type orderShipped struct {
	Name    string
	OrderID int
	URL     string
	ETA     string
	Items   []item
}

func (m orderShipped) Build(context.Context) (mail.Message, error) {
	return mail.Message{Subject: "Your order is on its way", View: "order-shipped", Data: m}, nil
}

var order = orderShipped{
	Name: "Ada", OrderID: 42, URL: "https://shop.example.com/orders/42?a=1&b=2", ETA: "Friday",
	Items: []item{{"Mug", 2}, {"Tea & biscuits", 1}},
}

func views(t testing.TB) fs.FS {
	t.Helper()
	sub, err := fs.Sub(embedded, "testdata/views")
	if err != nil {
		t.Fatal(err)
	}
	return sub
}

func shop(env map[string]string, templates fs.FS, routes func(*core.App)) origo.Options[core.App] {
	vars := map[string]string{"APP_NAME": "Shop", "MAIL_FROM_ADDRESS": "shop@example.com"}
	maps.Copy(vars, env)
	return origo.Options[core.App]{
		Env:       origo.NewEnv(vars),
		Config:    origo.Config{Channels: []core.Channel{web.New(web.Config{})}},
		Configure: func(cfg *origo.Config, _ *origo.Env) { origo.Section[mail.Config](cfg).Templates = templates },
		Routes:    routes,
	}
}

// deliver sends m in an app named Shop and returns the message its transport received.
func deliver(t *testing.T, env map[string]string, templates fs.FS, m mail.Mailable) (mail.Message, error) {
	t.Helper()
	var cmd *core.Command[core.NoInput, core.NoOutput]
	opts, sent := mailtest.Isolate(shop(env, templates, func(a *core.App) {
		cmd = a.Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
			err := mail.To(mail.Addr("ada@example.com")).Send(ctx, m)
			return core.NoOutput{}, err
		})
	}))
	app, err := origo.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = app.Close(t.Context()) }()
	if _, err := cmd.Call(t.Context(), core.NoInput{}); err != nil {
		mailtest.AssertNothingSent(t, sent)
		return mail.Message{}, err
	}
	return sent.Messages()[0].Message, nil
}

func golden(t *testing.T, name, got string) {
	t.Helper()
	p := filepath.Join("testdata", "golden", name)
	if *update {
		if err := os.WriteFile(p, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("%s differs; run go test -update and review the diff. Got:\n%s", name, got)
	}
}

func TestViewGolden(t *testing.T) {
	for _, view := range []string{"button", "panel", "table", "subcopy", "header", "footer", "order-shipped", "account/closed"} {
		t.Run(view, func(t *testing.T) {
			msg, err := deliver(t, nil, views(t), mail.Message{View: view, Data: order})
			if err != nil {
				t.Fatal(err)
			}
			name := strings.ReplaceAll(view, "/", "-")
			golden(t, name+".html", msg.HTML)
			golden(t, name+".txt", msg.Text)
		})
	}
	t.Run("logo", func(t *testing.T) {
		msg, err := deliver(t, map[string]string{"MAIL_LOGO_URL": "https://shop.example.com/logo.png"}, views(t), mail.Message{View: "header"})
		if err != nil {
			t.Fatal(err)
		}
		golden(t, "logo.html", msg.HTML)
		golden(t, "logo.txt", msg.Text)
	})
}

type shipInput struct {
	ID int `json:"id" http:"path=id"`
}

func TestShippingEmailsTheView(t *testing.T) {
	opts, sent := mailtest.Isolate(shop(nil, views(t), func(a *core.App) {
		a.HTTP("POST /orders/{id}/ship").Command(func(ctx context.Context, in shipInput) (core.NoOutput, core.NoErrors) {
			err := mail.To(mail.Addr("ada@example.com")).Send(ctx, orderShipped{Name: "Ada", OrderID: in.ID, URL: "https://shop.example.com/orders/42"})
			return core.NoOutput{}, err
		})
	}))
	origotest.New(t, opts).HTTP("POST /orders/42/ship").OK()
	mailtest.AssertSent(t, sent, func(m orderShipped, msg mail.Message) bool {
		return m.OrderID == 42 && strings.Contains(msg.Text, "Track it: https://shop.example.com/orders/42") &&
			strings.Contains(msg.HTML, "Hello Ada") && msg.View == "" && msg.Data == nil
	})
}

func TestBodies(t *testing.T) {
	for name, tt := range map[string]struct {
		msg        mail.Message
		html, text string // html is a part of the HTML body, text the whole text body
	}{
		"text view":             {mail.Message{View: "order-shipped", TextView: "order-shipped", Data: order}, "Hello Ada", "Ada & co, track it at https://shop.example.com/orders/42?a=1&b=2"},
		"text view alone":       {mail.Message{TextView: "order-shipped", Data: order}, "", "Ada & co, track it at https://shop.example.com/orders/42?a=1&b=2"},
		"HTML with a text view": {mail.Message{HTML: "<p>Hi</p>", TextView: "order-shipped", Data: order}, "<p>Hi</p>", "Ada & co, track it at https://shop.example.com/orders/42?a=1&b=2"},
		"text of its own":       {mail.Message{View: "order-shipped", Text: "By hand", Data: order}, "Hello Ada", "By hand"},
		"HTML alone":            {mail.Message{HTML: `<h1>Hi</h1><p><a href="https://example.com">Open</a></p>`}, "<h1>Hi</h1>", "Hi\n==\n\nOpen: https://example.com"},
		"text alone":            {mail.Message{Text: "a <b>"}, "", "a <b>"},
	} {
		t.Run(name, func(t *testing.T) {
			msg, err := deliver(t, nil, views(t), tt.msg)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(msg.HTML, tt.html) || (msg.HTML == "") != (tt.html == "") || msg.Text != tt.text {
				t.Errorf("HTML %q, text %q", msg.HTML, msg.Text)
			}
		})
	}
}

type failing struct{}

func (failing) Fails() (string, error) { return "", errors.New("s3cret") }

func TestViewErrors(t *testing.T) {
	templates := fstest.MapFS{
		"fails.html":         {Data: []byte("<p>\n{{index .Codes \"x\" \"y\"}}</p>")},
		"empty.html":         {Data: []byte(`{{template "mail::layout" .}}{{define "content"}}{{end}}`)},
		"button.html":        {Data: []byte(`{{template "mail::button" .}}`)},
		"odd.html":           {Data: []byte(`{{template "mail::button" (dict "Label")}}`)},
		"unquoted.html":      {Data: []byte(`{{template "mail::button" (dict 1 2)}}`)},
		"other.html":         {Data: []byte(`{{define "content"}}private to other{{end}}`)},
		"failsinside.txt":    {Data: []byte(`{{define "x"}}{{.Secret.Missing}}{{end}}{{render "x" .}}`)},
		"missingfield.html":  {Data: []byte(`{{.Title}}`)},
		"method.html":        {Data: []byte(`{{.Fails}}`)},
		"nilpointer.html":    {Data: []byte(`{{.Item.Name}}`)},
		"unknownblock.html":  {Data: []byte(`{{render . .}}`)},
		"endless.html":       {Data: []byte(`{{define "a"}}{{render "b" .}}{{end}}{{define "b"}}{{render "a" .}}{{end}}{{render "a" .}}`)},
		"endless.txt":        {Data: []byte(`{{define "a"}}{{render "a" .}}{{end}}{{render "a" .}}`)},
		"views/welcome.html": {Data: []byte(`Hi`)},
	}
	data := map[string]any{"Codes": map[string]string{"x": "s3cret"}, "Secret": "s3cret"}
	for name, tt := range map[string]struct {
		msg  mail.Message
		kind error
		want string
	}{
		"missing view":           {mail.Message{View: "nope"}, mail.ErrTemplate, `mail render: view "nope" not found: add nope.html to Config.Templates (check its go:embed line)`},
		"missing text view":      {mail.Message{TextView: "nope"}, mail.ErrTemplate, `mail render: text view "nope" not found: add nope.txt to Config.Templates (check its go:embed line)`},
		"view in directory":      {mail.Message{View: "welcome.html"}, mail.ErrTemplate, `view "welcome.html" not found: did you mean "views/welcome"?`},
		"view with a file":       {mail.Message{View: "fails.html"}, mail.ErrTemplate, `view "fails.html" not found: leave out the extension: "fails"`},
		"missing field":          {mail.Message{View: "missingfield", Data: struct{ Name string }{"s3cret"}}, mail.ErrTemplate, `at missingfield.html:1:2 <.Title>: can't evaluate field Title in type struct { Name string }`},
		"failing method":         {mail.Message{View: "method", Data: failing{}}, mail.ErrTemplate, `at method.html:1:2 <.Fails>`},
		"nil pointer":            {mail.Message{View: "nilpointer", Data: map[string]*item{"Item": nil}}, mail.ErrTemplate, `<.Item.Name>: nil pointer evaluating *mail_test.item.Name`},
		"unknown block":          {mail.Message{View: "unknownblock", Data: "x"}, mail.ErrTemplate, `<render . .>: no such template`},
		"endless render":         {mail.Message{View: "endless"}, mail.ErrTemplate, `<render "a" .>: render nests more than 100 deep: does the block render itself?`},
		"endless text":           {mail.Message{TextView: "endless"}, mail.ErrTemplate, `<render "a" .>: render nests more than 100 deep: does the block render itself?`},
		"view and HTML":          {mail.Message{View: "empty", HTML: "<p>"}, mail.ErrInvalidMessage, "mail validate: message has both a View and HTML"},
		"execution":              {mail.Message{View: "fails", Data: data}, mail.ErrTemplate, `mail render: execute HTML template "fails" at fails.html:2:2 <index .Codes "x" "y">`},
		"text execution":         {mail.Message{TextView: "failsinside", Data: data}, mail.ErrTemplate, `mail render: execute text template "failsinside" at failsinside.txt:1:23 <.Secret.Missing>: can't evaluate field Missing in type interface {}`},
		"button without a label": {mail.Message{View: "button", Data: map[string]any{"URL": "https://s3cret.example.com"}}, mail.ErrTemplate, `the button has no Label`},
		"button without a URL":   {mail.Message{View: "button", Data: map[string]any{"Label": "Pay", "URL": ""}}, mail.ErrTemplate, `the button has no URL`},
		"button to an app":       {mail.Message{View: "button", Data: map[string]any{"Label": "Pay", "URL": "shopapp://s3cret"}}, mail.ErrTemplate, `the URL of the button is not a whole http, https or mailto URL`},
		"button with a script":   {mail.Message{View: "button", Data: map[string]any{"Label": "Pay", "URL": "javascript:s3cret"}}, mail.ErrTemplate, `the URL of the button is not a whole http, https or mailto URL`},
		"button to a path":       {mail.Message{View: "button", Data: map[string]any{"Label": "Pay", "URL": "/s3cret"}}, mail.ErrTemplate, `the URL of the button is not a whole http, https or mailto URL`},
		"odd dict":               {mail.Message{View: "odd"}, mail.ErrTemplate, `execute HTML template "odd" at odd.html:1:27 <dict "Label">: dict takes names and values in pairs, but the number of its arguments is odd`},
		"dict without name":      {mail.Message{View: "unquoted"}, mail.ErrTemplate, `execute HTML template "unquoted" at unquoted.html:1:27 <dict 1 2>: dict takes a string as a name, not int`},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := deliver(t, nil, templates, tt.msg)
			if !errors.Is(err, tt.kind) || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error %v, want %v with %q", err, tt.kind, tt.want)
			}
			if strings.Contains(err.Error(), "s3cret") {
				t.Errorf("error quotes the data: %v", err)
			}
		})
	}
	if _, err := deliver(t, nil, nil, mail.Message{View: "x"}); !errors.Is(err, mail.ErrTemplate) {
		t.Errorf("without Config.Templates: %v", err)
	}
}

func TestBrokenTemplatesFailTheStart(t *testing.T) {
	for name, tt := range map[string]struct {
		env       map[string]string
		templates fs.FS
		want      string
	}{
		"syntax":                          {nil, fstest.MapFS{"bad.html": {Data: []byte("a\n{{")}}, `parse template "bad.html"`},
		"unknown function":                {nil, fstest.MapFS{"bad.txt": {Data: []byte("{{nope}}")}}, `function "nope" not defined`},
		"unknown component":               {nil, fstest.MapFS{"vendor/mail/buton.html": {}}, "vendor/mail/buton.html replaces mail::buton, which is not a mail component"},
		"two extensions":                  {nil, fstest.MapFS{"a.html": {}, "a.gohtml": {}}, `duplicate template "a"`},
		"partial named as a block":        {nil, fstest.MapFS{"footer.html": {Data: []byte("Shop Inc.")}, "v.html": {Data: []byte(`{{template "mail::layout" .}}{{define "content"}}{{end}}{{define "footer"}}{{template "mail::footer" (render "footer" .)}}{{end}}`)}}, `v.html includes "footer", which is both the file footer.html and a block of mail::layout: rename the file or move it to a directory, such as partials/`},
		"partial hidden by a block":       {nil, fstest.MapFS{"header.html": {}, "v.html": {Data: []byte(`{{template "mail::layout" .}}{{define "content"}}{{template "header" .}}{{end}}`)}}, `v.html includes "header", which is both the file header.html and a block of mail::layout`},
		"component with a hidden partial": {nil, fstest.MapFS{"footer.html": {}, "vendor/mail/footer.html": {Data: []byte(`{{template "footer" .}}`)}, "v.html": {Data: []byte(`{{template "mail::layout" .}}{{define "content"}}{{end}}`)}}, `vendor/mail/footer.html includes "footer", which is both the file footer.html and a block of mail::layout`},
		"misspelt component":              {nil, fstest.MapFS{"v.html": {Data: []byte(`{{if .}}{{template "mail::buton" .}}{{end}}`)}}, `v.html includes "mail::buton", but no file, block or component has this name`},
		"misspelt in a layout":            {nil, fstest.MapFS{"base.html": {Data: []byte(`{{template "mail::heder"}}{{template "content" .}}`)}, "v.html": {Data: []byte(`{{template "base" .}}{{define "content"}}{{end}}`)}}, `"mail::heder"`},
		"misspelt partial":                {nil, fstest.MapFS{"v.txt": {Data: []byte(`{{template "partials/addr" .}}`)}, "partials/address.txt": {}}, `v.txt includes "partials/addr", but no file, block or component has this name`},
		"no content":                      {nil, fstest.MapFS{"v.html": {Data: []byte(`{{template "mail::layout" .}}`)}}, `v.html does not define the block "content", which mail::layout needs`},
		"language":                        {map[string]string{"MAIL_LANG": `it"`}, nil, "MAIL_LANG must be a language tag, such as en or pt-BR"},
		"logo":                            {map[string]string{"MAIL_LOGO_URL": "/secret/logo.png"}, nil, "MAIL_LOGO_URL must be an http or https URL"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := origo.New(shop(tt.env, tt.templates, nil))
			if err == nil || !strings.Contains(err.Error(), tt.want) || strings.Contains(err.Error(), "/secret/") {
				t.Errorf("New = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestOverriddenComponents(t *testing.T) {
	templates := fstest.MapFS{
		"vendor/mail/button.html": {Data: []byte(`<p><a class="mine" href="{{.URL}}">{{.Label}} now</a></p>`)},
		"vendor/mail/footer.html": {Data: []byte(`<p>{{template "partials/address"}}</p>`)},
		"partials/address.html":   {Data: []byte(`1 Main Street, {{config.App.Name}}`)},
	}
	source, err := fs.ReadFile(views(t), "order-shipped.html")
	if err != nil {
		t.Fatal(err)
	}
	templates["order-shipped.html"] = &fstest.MapFile{Data: source}
	msg, err := deliver(t, nil, templates, order)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msg.HTML, `class="mine"`) || strings.Contains(msg.HTML, "button-cell") || !strings.Contains(msg.HTML, `class="wrapper"`) {
		t.Errorf("HTML:\n%s", msg.HTML)
	}
	if !strings.Contains(msg.Text, "Track it now: https://shop.example.com/orders/42") || !strings.Contains(msg.Text, "1 Main Street, Shop") {
		t.Errorf("text:\n%s", msg.Text)
	}
}

// A block belongs to its view, also when a file has the same name.
func TestFilesNamedAsBlocks(t *testing.T) {
	const idiom = `{{define "welcome"}}Hi {{.}}{{end}}{{template "welcome" .}}`
	layout, err := os.ReadFile("views/layout.html")
	if err != nil {
		t.Fatal(err)
	}
	view := func(body string) *fstest.MapFile {
		return &fstest.MapFile{Data: []byte(`{{template "mail::layout" .}}{{define "content"}}` + body + `{{end}}`)}
	}
	templates := fstest.MapFS{
		"welcome.html":         {Data: []byte(idiom)},
		"welcome.txt":          {Data: []byte(idiom)},
		"block.html":           {Data: []byte(`<p>{{block "block" .}}Hi{{end}}</p>`)},
		"tree.html":            {Data: []byte(`x{{with .}}{{template "tree.html" slice . 1}}{{end}}`)},
		"deep/tree.html":       {Data: []byte(`y{{with .}}{{template "tree.html" slice . 1}}{{end}}`)},
		"list.html":            {Data: []byte(`{{define "tree"}}z{{with .}}{{template "tree" slice . 1}}{{end}}{{end}}{{template "tree" .}}`)},
		"empty.html":           {},
		"content.html":         view("Content of content"),
		"footer.html":          view("Content of footer"),
		"other.html":           view("Content of other"),
		"partial.html":         view(`{{template "partials/footer"}}`),
		"partials/footer.html": {Data: []byte("Shop Inc.")},
	}
	for name, want := range map[string]mail.Rendered{
		"welcome": {HTML: "Hi Ada", Text: "Hi Ada"}, "block": {HTML: "<p>Hi</p>"}, "tree": {HTML: "xxxx"}, "deep/tree": {HTML: "yyyy"},
		"list": {HTML: "zzzz"}, "empty": {},
	} {
		if got, err := mail.RenderFS(templates, name, "Ada"); err != nil || got != want {
			t.Errorf("%s = %+v, %v, want %+v", name, got, err, want)
		}
	}
	for _, own := range []bool{false, true} {
		if own {
			templates["vendor/mail/layout.html"] = &fstest.MapFile{Data: layout}
		}
		for name, want := range map[string]string{"content": "Content of content", "footer": "Content of footer", "other": "Content of other", "partial": "Shop Inc."} {
			msg, err := deliver(t, nil, templates, mail.Message{View: name})
			if err != nil || msg.Text != "Shop\n\n"+want+"\n\n© Shop. All rights reserved." {
				t.Errorf("%s with a layout of the app %v = %q, %v", name, own, msg.Text, err)
			}
		}
	}
}

func TestLanguage(t *testing.T) {
	for _, tt := range []struct{ env, block, lang, footer string }{
		{"", "", "en", "© Shop. All rights reserved."},
		{"en-GB", "", "en-GB", "© Shop. All rights reserved."},
		{"it", "", "it", "© Shop"},
		{"it", `{{define "lang"}}fr{{end}}`, "fr", "© Shop"},
	} {
		msg, err := deliver(t, map[string]string{"MAIL_LANG": tt.env}, fstest.MapFS{
			"view.html": {Data: []byte(`{{template "mail::layout" .}}{{define "content"}}<p>Body</p>{{end}}` + tt.block)},
		}, mail.Message{View: "view"})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(msg.HTML, `<html lang="`+tt.lang+`">`) || msg.Text != "Shop\n\nBody\n\n"+tt.footer {
			t.Errorf("MAIL_LANG=%s: text %q, HTML:\n%s", tt.env, msg.Text, msg.HTML)
		}
	}
}

func TestButtonToAnApp(t *testing.T) {
	msg, err := deliver(t, nil, fstest.MapFS{"b.html": {Data: []byte(`{{template "mail::button" (dict "Label" "Open" "URL" .)}}`)}},
		mail.Message{View: "b", Data: htmltmpl.URL("shopapp://orders/1")})
	if err != nil || !strings.Contains(msg.HTML, `href="shopapp://orders/1"`) || msg.Text != "Open: shopapp://orders/1" {
		t.Errorf("text %q, %v, HTML:\n%s", msg.Text, err, msg.HTML)
	}
}

// An empty block replaces that of the layout, which must not run unescaped instead.
func TestEmptyBlock(t *testing.T) {
	msg, err := deliver(t, nil, fstest.MapFS{
		"base.html": {Data: []byte(`{{template "mail::layout" .}}{{define "subcopy"}}{{.}}{{end}}`)},
		"view.html": {Data: []byte(`{{template "base" .}}{{define "content"}}<p>Body</p>{{end}}{{define "subcopy"}}{{end}}{{define "footer"}}{{end}}`)},
	}, mail.Message{View: "view", Data: "<script>"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(msg.HTML, "<script") || msg.Text != "Shop\n\nBody" {
		t.Errorf("text %q, HTML:\n%s", msg.Text, msg.HTML)
	}
}

func TestHostileData(t *testing.T) {
	const script = `<script>alert("x")</script>`
	hostile := order
	hostile.Name = script + "\r\n\r\n==="
	hostile.ETA = script
	hostile.Items = []item{{script, 1}}
	hostile.URL = "https://example.com/?a=\"" + script
	for _, view := range []string{"order-shipped", "button", "panel", "table", "subcopy", "account/closed"} {
		msg, err := deliver(t, nil, views(t), mail.Message{View: view, Data: hostile})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(msg.HTML, "<script") || strings.Contains(msg.HTML, `href="javascript`) {
			t.Errorf("%s: unescaped HTML:\n%s", view, msg.HTML)
		}
		// Plain text runs nothing: it shows the data as it is, in one line.
		if strings.Contains(msg.Text, "&lt;") || strings.Contains(msg.Text, "\n\n===") {
			t.Errorf("%s: text:\n%s", view, msg.Text)
		}
	}
}

func TestViewsRenderConcurrently(t *testing.T) {
	want, err := deliver(t, nil, views(t), order)
	if err != nil {
		t.Fatal(err)
	}
	err = run(t, func(c *mail.Config) {
		c.Templates = views(t)
		c.From = mail.Addr("shop@example.com")
		c.Transport = transportFunc(func(_ context.Context, msg mail.Message) error {
			if msg.Subject == "" && !strings.Contains(msg.Text, "Goodbye") || msg.Subject != "" && !strings.Contains(msg.Text, "Track it: "+order.URL) {
				t.Errorf("text %q", msg.Text)
			}
			return nil
		})
	}, func(ctx context.Context) {
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				for _, m := range []mail.Mailable{order, mail.Message{View: "account/closed", Data: order}, order} {
					if err := mail.To(mail.Addr("ada@example.com")).Send(ctx, m); err != nil {
						t.Error(err)
					}
				}
			})
		}
		wg.Wait()
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(want.HTML, "Hello Ada") {
		t.Errorf("HTML:\n%s", want.HTML)
	}
}

func TestQueuedView(t *testing.T) {
	sent := mailtest.New()
	err := run(t, func(c *mail.Config) {
		c.Templates = views(t)
		c.From = mail.Addr("shop@example.com")
		c.Transport = sent
	}, func(ctx context.Context) {
		q, err := mail.To(mail.Addr("ada@example.com")).Queued(ctx, order)
		if err != nil {
			t.Error(err)
			return
		}
		payload, err := json.Marshal(q)
		if err != nil {
			t.Error(err)
			return
		}
		var back mail.Queued
		if err := json.Unmarshal(payload, &back, json.RejectUnknownMembers(true)); err != nil {
			t.Error(err)
			return
		}
		if _, err := mail.Deliver(ctx, back); err != nil {
			t.Error(err)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	got := sent.Messages()
	if len(got) != 1 || !strings.Contains(got[0].Message.HTML, "Hello Ada") || !strings.Contains(got[0].Message.Text, "Track it: "+order.URL) {
		t.Errorf("sent %+v", got)
	}
}

func TestRenderWithComponents(t *testing.T) {
	r, err := mail.RenderFS(views(t), "order-shipped", order)
	if err != nil || !strings.Contains(r.HTML, "button-primary") || !strings.HasPrefix(r.Text, "\nAda & co") {
		t.Errorf("RenderFS = %+v, %v", r, err)
	}
	// Without an app there is no name to show.
	if strings.Contains(r.HTML, "©") || strings.Contains(r.HTML, `class="header"`) {
		t.Errorf("RenderFS shows an empty name:\n%s", r.HTML)
	}
}

func TestLogBodies(t *testing.T) {
	for _, tt := range []struct {
		env        string
		level      slog.Level
		text, html bool
	}{
		{"local", slog.LevelInfo, true, false},
		{"testing", slog.LevelDebug, true, true},
		{"production", slog.LevelDebug, false, false},
		{"", slog.LevelDebug, false, false},
	} {
		var buf bytes.Buffer
		err := runIn(t, tt.env, func(c *mail.Config) {
			c.Logger = slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: tt.level}))
		}, func(ctx context.Context) {
			m := valid()
			m.Text, m.HTML = "", `<p><a href="https://example.com/reset">Reset</a></p>`
			if err := mail.Send(ctx, m); err != nil {
				t.Error(err)
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		lines := slices.Collect(strings.Lines(buf.String()))
		if text := strings.Contains(lines[0], `"text":"Reset: https://example.com/reset"`); text != tt.text {
			t.Errorf("APP_ENV=%s: first line %s", tt.env, lines[0])
		}
		if html := strings.Contains(buf.String(), `"html":`); html != tt.html || !tt.text && strings.Contains(buf.String(), "example.com/reset") {
			t.Errorf("APP_ENV=%s at %v: %s", tt.env, tt.level, buf.String())
		}
	}
}
