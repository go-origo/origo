// Package mail builds and delivers emails for origo apps.
//
// Importing the package registers it as an origo module: New and Run configure
// it from the MAIL_* environment variables and fail at startup on a bad value.
// Commands send emails using their invocation ctx:
//
//	err := mail.To(user).Send(ctx, WelcomeMail{Name: user.Name})
//
// Or send a Message directly:
//
//	err := mail.Send(ctx, mail.Message{
//		To:      []mail.Address{mail.Addr("ada@example.com")},
//		Subject: "Hello",
//		Text:    "Welcome!",
//	})
//
// A mailable can ask to be sent in the background, on a worker of origo/queue that tries
// again when the provider fails. The caller does not change, and there is no wiring:
//
//	func (WelcomeMail) ShouldQueue() bool { return true }
//
// An app without origo/queue sends it right after the database transaction, or at once.
// SendNow skips the queue for one call.
//
// # Views
//
// A mailable names a template of Config.Templates and passes it data. The HTML body is
// that view, and the text body is generated from it:
//
//	//go:embed *.html
//	var Templates embed.FS // package mails, in the directory of order-shipped.html
//
//	func (m OrderShipped) Build(context.Context) (mail.Message, error) {
//		return mail.Message{Subject: "Your order is on its way", View: "order-shipped", Data: m}, nil
//	}
//
//	Configure: func(cfg *origo.Config, _ *origo.Env) {
//		origo.Section[mail.Config](cfg).Templates = mails.Templates
//	},
//
// The layout and the components are those of Laravel, with their styles inline:
//
//	{{template "mail::layout" .}}
//
//	{{define "content"}}
//	<h1>Hello {{.Name}}</h1>
//	{{template "mail::panel" (render "eta" .)}}
//	{{template "mail::button" (dict "Label" "Track it" "URL" .TrackingURL)}}
//	{{end}}
//
//	{{define "eta"}}Arriving on {{.Day}}{{end}}
//
// The components, each of which takes one value:
//
//   - mail::layout has the blocks content, which the view must define, and subcopy,
//     header, footer, head and lang, which it may.
//   - mail::button takes Label, URL and, optionally, "Secondary" true and "Align" "center"
//     or "right". Without a label or a whole http, https or mailto URL the mail fails: pass
//     a link to an app, such as shopapp://orders/1, as a template.URL of html/template.
//   - mail::panel sets content apart, mail::table wraps a <table>, and mail::subcopy is
//     fine print for the block subcopy.
//   - mail::header shows the image at MAIL_LOGO_URL, or the app's name, APP_NAME.
//   - mail::footer shows the text it is given. That of the layout is a copyright line, in
//     English when MAIL_LANG is.
//
// The functions, besides those of html/template:
//
//   - dict makes one value of names and values.
//   - render returns the HTML of a {{define}} block of the view.
//   - isText is true while the view renders for the text body.
//   - mso writes markup that only Outlook shows, unescaped: pass it literals only.
//   - buttonURL returns its second value, the URL of a button whose label is the first, or
//     fails as mail::button does.
//   - config returns the app's configuration, config.App.Name, config.Mail.LogoURL and
//     config.Mail.Lang.
//
// A view includes another file by its path, as {{template "partials/address" .}}. One that
// defines blocks of mail::layout is a layout for the rest. Keep partials in a directory: at
// the top, footer.html would have the name of a block of mail::layout, and a view that
// includes it fails New and Run. So does a template that does not parse, or that includes
// a name which no file, block or component has, such as mail::buton. A layout may leave
// blocks to the views, and needs at least one.
//
// The file vendor/mail/button.html replaces the component mail::button. Start from a copy
// of the original, in the directory views of this module, and keep its {{if isText}}
// branch, which is the button of the text body. TextView names a .txt template to use as
// the text body instead.
//
// A go:embed pattern such as *.html leaves out directories, so name each one, and the .txt
// files, once the app has them:
//
//	//go:embed *.html *.txt partials vendor/mail
//	var Templates embed.FS
//
// # Drivers
//
// Built-in drivers are "log" (the default, for local development, which writes the
// recipients and the subject of each message to the log and, when APP_ENV is local or
// testing, its text), "smtp" (stdlib
// net/smtp with mandatory STARTTLS by default or implicit TLS via smtps://), and
// "failover" (tries named mailers in order).
//
// MAIL_URL alone chooses the mailer: its scheme, smtp, smtps or the name of one of
// Config.Drivers, is the driver. The same is true of the MAIL_<NAME>_URL of a named mailer.
// Without MAIL_URL the driver is log. MAIL_DRIVER is needed only for failover, for a URL
// whose scheme is not the name of its driver, and to log in spite of a URL. deploy:check
// and about show the mailer in use.
//
// # SMTP
//
// These need no driver of their own. Percent-encode reserved characters of a user or a
// password, such as @ as %40.
//
// Mailpit is a local inbox without an account, at http://localhost:8025, that needs
// tls=none:
//
//	docker run -d -p 8025:8025 -p 1025:1025 axllent/mailpit
//
//	MAIL_URL=smtp://localhost:1025?tls=none
//
// Mailtrap, whose sandbox catches the mail of a staging server, with the user and the
// password that the sandbox shows, and which delivers with an API token:
//
//	MAIL_URL=smtp://USER:PASSWORD@sandbox.smtp.mailtrap.io:2525
//	MAIL_URL=smtp://api:TOKEN@live.smtp.mailtrap.io:587
//
// SendGrid, whose user is the word apikey:
//
//	MAIL_URL=smtp://apikey:SG.xxxxxxxx@smtp.sendgrid.net:587
//
// Mailgun, whose tags are the header X-Mailgun-Tag in Message.Headers:
//
//	MAIL_URL=smtp://postmaster%40mg.example.com:PASSWORD@smtp.mailgun.org:587
//
// # Providers
//
// A driver for the API of a provider needs two steps: import it in bootstrap, then
// set its URL. Import each driver that the app may use in any environment: only the one that
// MAIL_URL chooses is opened.
//
//	import (
//		_ "github.com/go-origo/origo/mail/postmark" // in this module
//		_ "github.com/go-origo/origo/mail/resend"   // in this module
//		_ "github.com/go-origo/origo/mail/ses"      // a nested module: go get it
//	)
//
// Postmark, with the token of a server in the URL:
//
//	MAIL_URL=postmark://SERVER_TOKEN
//	MAIL_FROM_ADDRESS=noreply@example.com
//
// Resend, with its API key in the URL:
//
//	MAIL_URL=resend://re_xxxxxxxx
//	MAIL_FROM_ADDRESS=noreply@example.com
//
// Amazon SES, with the credentials of the standard AWS chain, never in the URL:
//
//	MAIL_URL=ses://default?region=eu-west-1
//	MAIL_FROM_ADDRESS=noreply@example.com
//
// Resend with SES as its backup. Each failover name is a mailer of
// MAIL_MAILERS, also available as mail.Use("ses"):
//
//	MAIL_DRIVER=failover
//	MAIL_FAILOVER=resend,ses
//	MAIL_MAILERS=resend,ses
//	MAIL_RESEND_URL=resend://re_xxxxxxxx
//	MAIL_SES_URL=ses://default?region=eu-west-1
//	MAIL_FROM_ADDRESS=noreply@example.com
//
// Failover favors delivery: after an ambiguous failure, such as a 5xx or a
// timeout, the next mailer sends a message the first may have delivered too.
//
// Tests capture messages with origo/mail/mailtest.
package mail

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/drivers"
)

// Built-in driver names accepted by MAIL_DRIVER and MailerConfig.Driver.
const (
	Log      = "log"
	SMTP     = "smtp"
	Failover = "failover"
)

// Default limits when Config leaves them zero.
const (
	DefaultTimeout            = 15 * time.Second
	DefaultMaxAttachmentBytes = int64(10 << 20)
)

// Transport delivers one validated Message. A Transport that also implements
// io.Closer is closed by Module.Stop when opened by a Driver.
type Transport interface {
	Send(ctx context.Context, msg Message) error
}

// MailableTransport is an optional Transport extension (used by mailtest.Fake)
// that also receives the original Mailable value alongside the built Message.
type MailableTransport interface {
	Transport
	SendMailable(ctx context.Context, msg Message, m Mailable) error
}

// Driver opens a Transport for a URL without connecting: inspection commands
// such as route:list open it too. Its error must never quote url.
type Driver struct {
	// Name is the value of MAIL_DRIVER, and the scheme of the URLs that select the
	// driver without it.
	Name string
	Open func(url string) (Transport, error)
	// Validate checks url without side effects, so that New, env:check and
	// deploy:check report a bad MAIL_URL before any Start. Its error must never
	// quote url. An empty url is always refused: Validate then gets "" and its
	// error should show the expected form. Nil only requires a non-empty url.
	Validate func(url string) error
	// Deploy returns deploy:check warnings for a valid url, such as a
	// clear-text endpoint; each follows the variable that selects the driver
	// ("MAIL_URL: ").
	// Its warnings must never quote url. Nil warns about nothing.
	Deploy func(url string) []string
}

// RegisterDriver adds d to the Config.Drivers of every app of the program, and returns d. A
// driver package calls it, so that importing the package is enough:
//
//	var Driver = mail.RegisterDriver(mail.Driver{...})
func RegisterDriver(d Driver) Driver {
	return drivers.Register(d, func(c *Config) *[]Driver { return &c.Drivers })
}

// MailerConfig configures one named mailer in Config.Mailers.
type MailerConfig struct {
	// Driver is optional with a URL, whose scheme names it, as in Config.Driver.
	Driver    string
	URL       string
	Failover  []string
	Transport Transport
}

// Config is the mail module configuration. Override it in bootstrap with
// origo.Section[mail.Config](cfg).
type Config struct {
	// Driver selects the default mailer (MAIL_DRIVER): Log, SMTP, Failover, or the
	// name of one of Drivers. Empty is the driver that the scheme of URL names or,
	// without a URL, Log. A URL of another driver than this one fails New and Run,
	// except for Log and Failover, which take no URL and ignore it.
	Driver string
	// URL is the address the default driver uses (MAIL_URL), such as
	// smtp://user:pass@smtp.example.com:587. Its scheme, smtp, smtps or the name of
	// one of Drivers, selects the driver when Driver is empty. Errors never quote it.
	URL string
	// Failover lists named mailers tried in order when Driver is Failover (MAIL_FAILOVER).
	Failover []string
	// Mailers defines additional named mailers selected with Use(name).
	// Environment variables: MAIL_MAILERS=a,b with MAIL_<NAME>_URL,
	// MAIL_<NAME>_DRIVER, and MAIL_<NAME>_FAILOVER.
	Mailers map[string]MailerConfig
	// From is the default sender applied when a Message omits From
	// (MAIL_FROM_ADDRESS, MAIL_FROM_NAME).
	From Address
	// ReplyTo is an optional default Reply-To address (MAIL_REPLY_TO).
	ReplyTo Address
	// AlwaysTo reroutes every outgoing message to this single address
	// (MAIL_ALWAYS_TO), intended for staging environments. deploy:check warns
	// when set.
	AlwaysTo Address
	// Timeout caps each send when ctx has no shorter deadline (MAIL_TIMEOUT).
	// Failover gives it to each mailer in turn, so that one that hangs does not
	// use up the time of the next. 0 selects DefaultTimeout.
	Timeout time.Duration
	// MaxAttachmentBytes caps total attachment bytes per message
	// (MAIL_MAX_ATTACHMENT_BYTES). 0 selects DefaultMaxAttachmentBytes.
	MaxAttachmentBytes int64
	// Queue names the queue of origo/queue where the queued messages wait
	// (MAIL_QUEUE). Empty is its default queue or, when QUEUE_QUEUES does not
	// name that one, the first of its queues by name. Set it in every process of
	// an app whose processes name different queues: one that queues and its worker
	// could otherwise choose different ones, and the mail would wait.
	Queue string
	// Templates is an optional fs.FS of .html/.gohtml and .txt/.gotxt templates,
	// compiled at startup, for Message.View, Message.TextView and Render. A file in
	// vendor/mail/, such as vendor/mail/button.html, replaces that mail component. An
	// embed.FS holds only what its go:embed line names, such as
	// "*.html *.txt partials vendor/mail": *.html alone leaves out the directories.
	Templates fs.FS
	// LogoURL is the public address of the image in the header of mail::layout
	// (MAIL_LOGO_URL): a PNG 64 pixels tall, since Gmail and Outlook show no SVG. Empty
	// shows the app's name.
	LogoURL string
	// Lang is the language of the mails for mail::layout (MAIL_LANG), such as "it" or
	// "pt-BR". Empty is "en". A view in another one defines the block lang.
	Lang string
	// Drivers are additional drivers besides Log, SMTP, and Failover.
	// Importing the package of one adds it. Append one of the app's own, which
	// replaces an imported one with its name.
	Drivers []Driver
	// Transport replaces the default mailer with a custom Transport (such as
	// mailtest.Fake). Whoever sets it closes it.
	Transport Transport
	// Logger is used by the Log driver, which writes the recipients and the subject and,
	// when APP_ENV is local or testing, the text body at the info level and the HTML body
	// at the debug level. Nil uses slog.Default().
	Logger *slog.Logger
	// Now sets the Date header clock. Nil uses core.Now (the app's clock).
	Now func() time.Time
}

var module = origo.Register(origo.Module[Config, *state]{
	Name: "mail",
	Default: Config{
		Timeout:            DefaultTimeout,
		MaxAttachmentBytes: DefaultMaxAttachmentBytes,
	},
	Env: func(c *Config, env *origo.Env) {
		c.Driver = env.String("DRIVER", c.Driver)
		c.URL = env.String("URL", c.URL)
		if f := env.List("FAILOVER"); f != nil {
			c.Failover = f
		}
		c.From.Email = env.String("FROM_ADDRESS", c.From.Email)
		c.From.Name = env.String("FROM_NAME", c.From.Name)
		c.ReplyTo.Email = env.String("REPLY_TO", c.ReplyTo.Email)
		c.AlwaysTo.Email = env.String("ALWAYS_TO", c.AlwaysTo.Email)
		c.Timeout = env.Duration("TIMEOUT", c.Timeout)
		c.MaxAttachmentBytes = env.Int64("MAX_ATTACHMENT_BYTES", c.MaxAttachmentBytes)
		c.Queue = env.String("QUEUE", c.Queue)
		c.LogoURL = env.String("LOGO_URL", c.LogoURL)
		c.Lang = env.String("LANG", c.Lang)
		for _, name := range env.List("MAILERS") {
			if c.Mailers == nil {
				c.Mailers = map[string]MailerConfig{}
			}
			prefix := strings.ToUpper(name) + "_"
			mc := c.Mailers[name]
			mc.Driver = env.String(prefix+"DRIVER", mc.Driver)
			mc.URL = env.String(prefix+"URL", mc.URL)
			if f := env.List(prefix + "FAILOVER"); f != nil {
				mc.Failover = f
			}
			c.Mailers[name] = mc
		}
	},
	Validate: validate,
	Start:    start,
	Setup:    setup,
	Stop:     stop,
	Deploy:   deploy,
	Uses:     uses,
	Describe: func(st *state) string { return st.desc },
})

type mailerEntry struct {
	transport Transport
	closer    io.Closer
}

type state struct {
	defaultMailer mailerEntry
	mailers       map[string]mailerEntry
	desc          string
	from          Address
	replyTo       Address
	alwaysTo      Address
	timeout       time.Duration
	maxAttach     int64
	templates     *templateSet
	logoURL       string
	lang          string
	now           func(context.Context) time.Time
	queue         string
	queued        bool // the app has a queue channel, set by setup
}

func clockOf(now func() time.Time) func(context.Context) time.Time {
	if now == nil {
		return core.Now
	}
	return func(context.Context) time.Time { return now() }
}

func validMailerName(name string) bool {
	return name != "" && len(name) <= 32 && name[0] >= 'a' && name[0] <= 'z' &&
		strings.Trim(name, "abcdefghijklmnopqrstuvwxyz0123456789_") == ""
}

func findDriver(name string, from []Driver) (*Driver, bool) {
	for i := range from {
		if from[i].Name == name {
			return &from[i], true
		}
	}
	return nil, false
}

// defaultMailer returns the default mailer of cfg, which logs unless it is configured.
func defaultMailer(cfg Config) MailerConfig {
	mc := MailerConfig{Driver: cfg.Driver, URL: cfg.URL, Failover: cfg.Failover, Transport: cfg.Transport}
	if mc.Driver == "" && mc.URL == "" {
		mc.Driver = Log
	}
	return mc
}

// pick returns the name of the driver of mc: its Driver or, when that is empty, the one that
// the scheme of its URL names.
func pick(mc MailerConfig, from []Driver) (string, error) {
	if mc.Driver == Log || mc.Driver == Failover {
		return mc.Driver, nil
	}
	if strings.Contains(mc.Driver, "://") {
		// Do not quote it: the URL holds a key or a password.
		return "", errors.New("the driver is a URL: set it as MAIL_URL, or MAIL_<NAME>_URL for a named mailer, and leave the driver unset")
	}
	scheme, _, ok := strings.Cut(mc.URL, "://")
	scheme = strings.ToLower(scheme)
	ok = ok && scheme != "" && len(scheme) <= 32 && strings.Trim(scheme, "abcdefghijklmnopqrstuvwxyz0123456789+.-") == ""
	var named string
	if ok {
		if scheme == "smtp" || scheme == "smtps" {
			named = SMTP
		} else if i := slices.IndexFunc(from, func(d Driver) bool { return strings.EqualFold(d.Name, scheme) }); i >= 0 {
			named = from[i].Name
		}
	}
	switch {
	case mc.Driver != "" && named != "" && named != mc.Driver:
		return "", fmt.Errorf("driver is %q but the scheme of the URL is that of driver %q: remove the driver or change one of them", mc.Driver, named)
	case mc.Driver != "":
		return mc.Driver, nil
	case named != "":
		return named, nil
	case mc.URL == "":
		return "", errors.New("neither a driver nor a URL is set")
	case !ok:
		return "", fmt.Errorf("the URL does not start with the name of its driver, as smtp:// does (%s)", available("", from, SMTP, "smtps"))
	}
	return "", fmt.Errorf("no driver for the URL scheme %q (%s)", scheme, available(scheme, from, SMTP, "smtps"))
}

// available lists the names builtin and those of from, for an error about name, which is none
// of them.
func available(name string, from []Driver, builtin ...string) string {
	names := builtin
	for _, d := range from {
		names = append(names, d.Name)
	}
	return "available: " + strings.Join(names, ", ") + "; " + drivers.Import("mail", name, "postmark", "resend", "ses")
}

func validateMailerConfig(label string, mc MailerConfig, cfg Config) error {
	if mc.Transport != nil {
		return nil
	}
	driver, err := pick(mc, cfg.Drivers)
	if err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	switch driver {
	case Log:
		return nil
	case SMTP:
		if mc.URL == "" {
			return fmt.Errorf("%s: driver is smtp but URL is not set", label)
		}
		if _, err := parseSMTPURL(mc.URL); err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
		return nil
	case Failover:
		if len(mc.Failover) == 0 {
			return fmt.Errorf("%s: failover driver requires at least one mailer", label)
		}
		for _, target := range mc.Failover {
			if _, ok := cfg.Mailers[target]; !ok {
				return fmt.Errorf("%s: failover references unknown mailer %q", label, target)
			}
		}
		return nil
	default:
		if d, ok := findDriver(driver, cfg.Drivers); ok {
			if d.Open == nil {
				return fmt.Errorf("%s: driver %q has nil Open", label, d.Name)
			}
			if mc.URL == "" {
				if d.Validate != nil {
					if err := d.Validate(""); err != nil {
						return fmt.Errorf("%s: driver %q requires a URL: %w", label, d.Name, err)
					}
				}
				return fmt.Errorf("%s: driver %q requires a URL", label, d.Name)
			}
			if d.Validate != nil {
				if err := d.Validate(mc.URL); err != nil {
					return fmt.Errorf("%s: %w", label, err)
				}
			}
			return nil
		}
		return fmt.Errorf("%s: unknown driver %q (%s)", label, driver, available(driver, cfg.Drivers, Log, SMTP, Failover))
	}
}

func checkFailoverCycles(cfg Config) error {
	const (
		unvisited = 0
		visiting  = 1
		visited   = 2
	)
	marks := make(map[string]int, len(cfg.Mailers))
	var visit func(name string) error
	visit = func(name string) error {
		switch marks[name] {
		case visiting:
			return fmt.Errorf("failover cycle involving mailer %q", name)
		case visited:
			return nil
		}
		marks[name] = visiting
		mc := cfg.Mailers[name]
		if mc.Transport == nil && mc.Driver == Failover {
			for _, next := range mc.Failover {
				if err := visit(next); err != nil {
					return err
				}
			}
		}
		marks[name] = visited
		return nil
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Mailers)) {
		if err := visit(name); err != nil {
			return err
		}
	}
	return nil
}

func validate(cfg Config) error {
	var errs []error
	if cfg.Timeout < 0 {
		errs = append(errs, errors.New("MAIL_TIMEOUT must not be negative"))
	}
	if cfg.MaxAttachmentBytes < 0 {
		errs = append(errs, errors.New("MAIL_MAX_ATTACHMENT_BYTES must not be negative"))
	}
	if cfg.From.Email != "" {
		if err := validateAddress(cfg.From); err != nil {
			errs = append(errs, errors.New("MAIL_FROM_ADDRESS: "+err.Error()))
		}
	} else if hasUnsafeHeaderChars(cfg.From.Name) {
		errs = append(errs, errors.New("MAIL_FROM_NAME contains control characters"))
	}
	if cfg.ReplyTo.Email != "" {
		if err := validateAddress(cfg.ReplyTo); err != nil {
			errs = append(errs, errors.New("MAIL_REPLY_TO: "+err.Error()))
		}
	}
	if cfg.AlwaysTo.Email != "" {
		if err := validateAddress(cfg.AlwaysTo); err != nil {
			errs = append(errs, errors.New("MAIL_ALWAYS_TO: "+err.Error()))
		}
	}
	if cfg.LogoURL != "" {
		if u, err := url.Parse(cfg.LogoURL); err != nil || u.Scheme != "https" && u.Scheme != "http" || u.Host == "" {
			errs = append(errs, errors.New("MAIL_LOGO_URL must be an http or https URL"))
		}
	}
	if cfg.Lang != "" && !languageTag.MatchString(cfg.Lang) {
		errs = append(errs, errors.New("MAIL_LANG must be a language tag, such as en or pt-BR"))
	}
	if err := validateMailerConfig("default mailer", defaultMailer(cfg), cfg); err != nil {
		errs = append(errs, err)
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Mailers)) {
		if !validMailerName(name) {
			errs = append(errs, fmt.Errorf("mailer name %q must be lower case letters, digits and _, starting with a letter, at most 32 bytes", name))
			continue
		}
		if err := validateMailerConfig("mailer "+name, cfg.Mailers[name], cfg); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) == 0 {
		if err := checkFailoverCycles(cfg); err != nil {
			errs = append(errs, err)
		}
	}
	if cfg.Templates != nil {
		if _, err := compileTemplates(cfg.Templates); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func openLeaf(mc MailerConfig, cfg Config) (mailerEntry, error) {
	if mc.Transport != nil {
		return mailerEntry{transport: mc.Transport}, nil
	}
	driver, err := pick(mc, cfg.Drivers)
	if err != nil {
		return mailerEntry{}, err
	}
	switch driver {
	case Log:
		return mailerEntry{transport: &logTransport{logger: cfg.Logger}}, nil
	case SMTP:
		t, err := openSMTP(mc.URL)
		if err != nil {
			return mailerEntry{}, err
		}
		return mailerEntry{transport: t}, nil
	default:
		d, ok := findDriver(driver, cfg.Drivers)
		if !ok {
			return mailerEntry{}, fmt.Errorf("unknown mail driver %q", driver)
		}
		tr, err := d.Open(mc.URL)
		if err != nil {
			return mailerEntry{}, err
		}
		cl, _ := tr.(io.Closer)
		return mailerEntry{transport: tr, closer: cl}, nil
	}
}

func start(cfg Config) (*state, error) {
	ts, err := compileTemplates(cfg.Templates)
	if err != nil {
		return nil, err
	}
	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = DefaultTimeout
	}
	maxAttach := cfg.MaxAttachmentBytes
	if maxAttach == 0 {
		maxAttach = DefaultMaxAttachmentBytes
	}
	st := &state{
		mailers:   make(map[string]mailerEntry, len(cfg.Mailers)),
		from:      cfg.From,
		replyTo:   cfg.ReplyTo,
		alwaysTo:  cfg.AlwaysTo,
		timeout:   timeout,
		maxAttach: maxAttach,
		templates: ts,
		logoURL:   cfg.LogoURL,
		lang:      cfg.Lang,
		now:       clockOf(cfg.Now),
		desc:      uses(cfg),
		queue:     cfg.Queue,
	}
	cleanup := func() {
		_ = stop(context.Background(), st)
	}

	// Open leaf mailers first, then wire failover mailers in topological order.
	var resolveMailer func(name string) (mailerEntry, error)
	resolveMailer = func(name string) (mailerEntry, error) {
		if existing, ok := st.mailers[name]; ok {
			return existing, nil
		}
		mc := cfg.Mailers[name]
		if mc.Transport == nil && mc.Driver == Failover {
			chain := make([]Transport, 0, len(mc.Failover))
			for _, target := range mc.Failover {
				sub, err := resolveMailer(target)
				if err != nil {
					return mailerEntry{}, err
				}
				chain = append(chain, sub.transport)
			}
			entry := mailerEntry{
				transport: &failoverTransport{names: slices.Clone(mc.Failover), chain: chain, timeout: timeout},
			}
			st.mailers[name] = entry
			return entry, nil
		}
		entry, err := openLeaf(mc, cfg)
		if err != nil {
			return mailerEntry{}, err
		}
		st.mailers[name] = entry
		return entry, nil
	}

	for _, name := range slices.Sorted(maps.Keys(cfg.Mailers)) {
		if _, err := resolveMailer(name); err != nil {
			cleanup()
			return nil, fmt.Errorf("mailer %s: %w", name, err)
		}
	}

	def := defaultMailer(cfg)
	if def.Transport == nil && def.Driver == Failover {
		chain := make([]Transport, 0, len(def.Failover))
		for _, target := range def.Failover {
			chain = append(chain, st.mailers[target].transport)
		}
		st.defaultMailer = mailerEntry{
			transport: &failoverTransport{names: slices.Clone(def.Failover), chain: chain, timeout: timeout},
		}
	} else {
		entry, err := openLeaf(def, cfg)
		if err != nil {
			cleanup()
			return nil, err
		}
		st.defaultMailer = entry
	}
	return st, nil
}

func stop(_ context.Context, st *state) error {
	var errs []error
	if st.defaultMailer.closer != nil {
		errs = append(errs, st.defaultMailer.closer.Close())
	}
	for _, name := range slices.Sorted(maps.Keys(st.mailers)) {
		if c := st.mailers[name].closer; c != nil {
			errs = append(errs, c.Close())
		}
	}
	return errors.Join(errs...)
}

// uses names the default mailer and the named ones, or returns "" when the URL of the default
// one says no valid driver.
func uses(cfg Config) string {
	mc := defaultMailer(cfg)
	desc := "custom"
	if mc.Transport == nil {
		driver, err := pick(mc, cfg.Drivers)
		if err != nil {
			return ""
		}
		desc = driver
		switch driver {
		case SMTP:
			opt, err := parseSMTPURL(mc.URL)
			if err != nil {
				return ""
			}
			desc = opt.describe()
		case Failover:
			desc = "failover(" + strings.Join(mc.Failover, ",") + ")"
		}
	}
	if len(cfg.Mailers) > 0 {
		desc += " (mailers: " + strings.Join(slices.Sorted(maps.Keys(cfg.Mailers)), ", ") + ")"
	}
	return desc
}

func deploy(cfg Config) []string {
	var warns []string
	if cfg.From.Email == "" {
		warns = append(warns, "MAIL_FROM_ADDRESS is not set: messages without an explicit From will fail")
	}
	if cfg.AlwaysTo.Email != "" {
		warns = append(warns, "MAIL_ALWAYS_TO is set: all outgoing messages are rerouted to a single address")
	}
	checkMailer := func(prefix string, mc MailerConfig) {
		driver, err := pick(mc, cfg.Drivers)
		if err != nil || mc.Transport != nil {
			return
		}
		label := prefix + "DRIVER"
		if mc.Driver == "" {
			label = prefix + "URL"
		}
		switch driver {
		case Log:
			warns = append(warns, label+" uses the log driver: emails are logged instead of delivered")
		case SMTP:
			if w := smtpDeployWarning(label, mc.URL); w != "" {
				warns = append(warns, w)
			}
		default:
			if d, ok := findDriver(driver, cfg.Drivers); ok && d.Deploy != nil {
				for _, w := range d.Deploy(mc.URL) {
					warns = append(warns, label+": "+w)
				}
			}
		}
	}
	checkMailer("MAIL_", defaultMailer(cfg))
	for _, name := range slices.Sorted(maps.Keys(cfg.Mailers)) {
		checkMailer("MAIL_"+strings.ToUpper(name)+"_", cfg.Mailers[name])
	}
	return warns
}

func smtpDeployWarning(label, rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || rawURL == "" {
		return ""
	}
	if strings.EqualFold(u.Query().Get("tls"), "none") {
		return label + " disables SMTP TLS (tls=none): credentials and messages may travel in clear text"
	}
	host := u.Hostname()
	if host == "localhost" || host == "127.0.0.1" || host == "::1" {
		return label + " points at a loopback SMTP host"
	}
	return ""
}

// Pending builds a mail delivery with recipients and an optional named mailer.
// Pending is immutable: every builder method returns a new copy.
type Pending struct {
	mailer string
	to     []Address
	cc     []Address
	bcc    []Address
	delay  time.Duration
}

// To starts a Pending delivery addressed to addrs.
func To(addrs ...Addresser) Pending { return (Pending{}).To(addrs...) }

// Cc starts a Pending delivery copying addrs.
func Cc(addrs ...Addresser) Pending { return (Pending{}).Cc(addrs...) }

// Bcc starts a Pending delivery blind-copying addrs.
func Bcc(addrs ...Addresser) Pending { return (Pending{}).Bcc(addrs...) }

// Use starts a Pending delivery routed through the named mailer from Config.Mailers.
func Use(mailer string) Pending { return Pending{mailer: mailer} }

// To appends primary recipients to p.
func (p Pending) To(addrs ...Addresser) Pending {
	p.to = appendAddrs(p.to, addrs)
	return p
}

// Cc appends carbon-copy recipients to p.
func (p Pending) Cc(addrs ...Addresser) Pending {
	p.cc = appendAddrs(p.cc, addrs)
	return p
}

// Bcc appends blind-carbon-copy recipients to p.
func (p Pending) Bcc(addrs ...Addresser) Pending {
	p.bcc = appendAddrs(p.bcc, addrs)
	return p
}

// Use routes p through the named mailer from Config.Mailers.
func (p Pending) Use(mailer string) Pending {
	p.mailer = mailer
	return p
}

func appendAddrs(base []Address, addrs []Addresser) []Address {
	out := make([]Address, len(base), len(base)+len(addrs))
	copy(out, base)
	for _, a := range addrs {
		if a != nil {
			out = append(out, a.MailAddress())
		}
	}
	return out
}

// Send builds and delivers m using the app's default mailer: see Pending.Send.
func Send(ctx context.Context, m Mailable) error {
	return (Pending{}).Send(ctx, m)
}

// SendNow is Send for a caller that waits for the provider: see Pending.SendNow.
func SendNow(ctx context.Context, m Mailable) error {
	return (Pending{}).SendNow(ctx, m)
}

type sendTimeKey struct{}

func sendTime(ctx context.Context) time.Time {
	if t, ok := ctx.Value(sendTimeKey{}).(time.Time); ok {
		return t
	}
	return core.Now(ctx)
}

// Send builds m, merges p's recipients and the app's defaults, validates the
// message, and delivers it through the selected mailer: on a worker of origo/queue when m
// says so with ShouldQueue, else before it returns.
func (p Pending) Send(ctx context.Context, m Mailable) error {
	return p.deliver(ctx, m, true)
}

// SendNow is Send without the queue, also for a mailable with ShouldQueue. It returns the
// error of the provider, and does not wait for the transaction of ctx.
func (p Pending) SendNow(ctx context.Context, m Mailable) error {
	return p.deliver(ctx, m, false)
}

func (p Pending) deliver(ctx context.Context, m Mailable, mayQueue bool) error {
	st, err := module.From(ctx)
	if err != nil {
		return err
	}
	entry, msg, err := st.build(ctx, p, m)
	if err != nil {
		return err
	}
	if mayQueue && p.queues(m) {
		return st.enqueue(ctx, p, entry, msg, m)
	}
	return st.send(ctx, entry, msg, m)
}

func (st *state) send(ctx context.Context, entry mailerEntry, msg Message, m Mailable) error {
	msg.ID = cmp.Or(msg.ID, uuid.NewV7().String())
	if st.alwaysTo.Email != "" {
		msg.To = []Address{st.alwaysTo}
		msg.Cc = nil
		msg.Bcc = nil
	}
	sendCtx := context.WithValue(ctx, sendTimeKey{}, st.now(ctx))
	return deliver(sendCtx, entry.transport, st.timeout, msg, m)
}

// build returns the validated message of m and the mailer that sends it.
func (st *state) build(ctx context.Context, p Pending, m Mailable) (mailerEntry, Message, error) {
	if m == nil {
		return mailerEntry{}, Message{}, fail(ErrInvalidMessage, p.mailer, "send", "mailable is nil", nil)
	}
	entry := st.defaultMailer
	if p.mailer != "" {
		var ok bool
		entry, ok = st.mailers[p.mailer]
		if !ok {
			return mailerEntry{}, Message{}, fail(ErrUnknownMailer, p.mailer, "send", fmt.Sprintf("mailer %q is not configured", p.mailer), nil)
		}
	}
	msg, err := m.Build(ctx)
	if err != nil {
		return mailerEntry{}, Message{}, err
	}
	msg = msg.clone()
	if err := st.renderBodies(ctx, &msg); err != nil {
		return mailerEntry{}, Message{}, err
	}
	msg.To = append(msg.To, p.to...)
	msg.Cc = append(msg.Cc, p.cc...)
	msg.Bcc = append(msg.Bcc, p.bcc...)
	if msg.From.Email == "" {
		msg.From = st.from
	}
	if len(msg.ReplyTo) == 0 && st.replyTo.Email != "" {
		msg.ReplyTo = []Address{st.replyTo}
	}
	if err := validateMessage(msg, st.maxAttach); err != nil {
		return mailerEntry{}, Message{}, err
	}
	return entry, msg, nil
}
