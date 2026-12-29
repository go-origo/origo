// Package sms sends text messages from origo apps.
//
// Importing the package registers it as an origo module: New and Run configure it from
// the SMS_* environment variables and fail at startup on a bad value. Commands send
// texts using their invocation ctx:
//
//	err := sms.To(user.Phone).Send(ctx, sms.Text("Your code is "+code))
//
// Where the caller of a command chooses the number, anybody can run up the bill of the app.
// Limit such a command with cache.Throttle of origo/cache, once per number, as Normalize
// returns it, and once per client, with core.ClientNetwork.
//
// A text can be a type of the app, which can ask to be sent in the background, on a worker
// of origo/queue that tries again when the provider fails. The caller does not change, and
// there is no wiring:
//
//	type OrderShipped struct{ Number string }
//
//	func (m OrderShipped) Text() string    { return "Order " + m.Number + " has shipped" }
//	func (OrderShipped) ShouldQueue() bool { return true }
//
//	err := sms.To(order.Phone).Send(ctx, OrderShipped{order.Number})
//
// An app without origo/queue sends it right after the database transaction, or at once.
// SendNow skips the queue for one call. The jobs table holds a queued text as plain text, so
// login codes do without ShouldQueue.
//
// Send returns once the provider accepts the text. A carrier can still refuse it later,
// which only the provider's portal shows: in the US, for example, texts from numbers that
// are not registered for 10DLC.
//
// # Drivers
//
// The default driver, "log", needs no account: it logs who a text would go to, with the
// number masked, at info level, and what it says at debug level, since texts hold login
// codes. slog.SetLogLoggerLevel(slog.LevelDebug) in main shows them during development.
//
// The providers are packages of this module. Import them in bootstrap once, and the
// environment switches between them:
//
//	import (
//		_ "github.com/go-origo/origo/sms/telnyx"
//		_ "github.com/go-origo/origo/sms/twilio"
//	)
//
// Telnyx, with its API key in the URL:
//
//	SMS_DRIVER=telnyx
//	SMS_URL=telnyx://KEY@default
//	SMS_FROM=+15555550100
//
// Twilio, with the account and its auth token, or an API key and the account:
//
//	SMS_DRIVER=twilio
//	SMS_URL=twilio://ACCOUNT_SID:AUTH_TOKEN@default
//	SMS_URL=twilio://API_KEY_SID:SECRET@ACCOUNT_SID
//	SMS_FROM=+15555550100
//
// A second account, for sms.Use("alerts"):
//
//	SMS_SENDERS=alerts
//	SMS_ALERTS_DRIVER=telnyx
//	SMS_ALERTS_URL=telnyx://KEY@default
//	SMS_ALERTS_FROM=+15555550150
//
// On a staging server, SMS_ALWAYS_TO=+15555550123 sends every text to that number.
//
// Tests capture texts with origo/sms/smstest.
package sms

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/internal/drivers"
)

// Log is the built-in driver, the default of SMS_DRIVER.
const Log = "log"

// DefaultTimeout caps each send when Config.Timeout is zero.
const DefaultTimeout = 10 * time.Second

// Transport delivers one validated Message and returns once the provider accepted it.
// Its errors never quote a phone number, the text or a credential; an *Error tells what
// went wrong. A Transport that also implements io.Closer is closed with the app when a
// Driver opened it.
type Transport interface {
	Send(ctx context.Context, msg Message) error
}

// Driver opens a Transport for a URL without connecting: inspection commands such as
// route:list open it too. Its error must never quote url.
type Driver struct {
	Name string
	Open func(url string) (Transport, error)
	// Validate checks url without side effects, so that New, env:check and deploy:check
	// report a bad SMS_URL before any Start. Its error must never quote url. An empty
	// url is always refused: Validate then gets "" and its error should show the
	// expected form. Nil only requires a non-empty url.
	Validate func(url string) error
	// Deploy returns deploy:check warnings for a valid url; each follows the sender's
	// label ("SMS_DRIVER: "). Its warnings must never quote url. Nil warns about nothing.
	Deploy func(url string) []string
}

// RegisterDriver adds d to the Config.Drivers of every app of the program, and returns d. A
// driver package calls it, so that importing the package is enough:
//
//	var Driver = sms.RegisterDriver(sms.Driver{...})
func RegisterDriver(d Driver) Driver {
	return drivers.Register(d, func(c *Config) *[]Driver { return &c.Drivers })
}

// SenderConfig configures one named sender in Config.Senders.
type SenderConfig struct {
	Driver string
	URL    string
	// From is what its messages come from. Empty is Config.From.
	From      string
	Transport Transport
}

// Config is the sms module configuration. Override it in bootstrap with
// origo.Section[sms.Config](cfg).
type Config struct {
	// Driver selects the default sender (SMS_DRIVER): Log (default) or the name of one
	// of Drivers.
	Driver string
	// URL is the address the default driver uses (SMS_URL), such as
	// telnyx://KEY@default. Errors never quote it.
	URL string
	// From is the number, short code or alphanumeric sender ID that messages come from
	// (SMS_FROM), unless the message or its sender has its own.
	From string
	// AlwaysTo sends every message to this one number (SMS_ALWAYS_TO), for staging
	// environments. deploy:check warns when set.
	AlwaysTo string
	// Timeout caps each send when ctx has no shorter deadline (SMS_TIMEOUT). 0 selects
	// DefaultTimeout.
	Timeout time.Duration
	// Senders defines additional named senders selected with Use(name). Environment
	// variables: SMS_SENDERS=a,b with SMS_<NAME>_DRIVER, SMS_<NAME>_URL and
	// SMS_<NAME>_FROM.
	Senders map[string]SenderConfig
	// Queue names the queue of origo/queue where the queued messages wait (SMS_QUEUE).
	// Empty is its default queue or, when QUEUE_QUEUES does not name that one, the first
	// of its queues by name. Set it in every process of an app whose processes name
	// different queues: one that queues and its worker could otherwise choose different
	// ones, and the message would wait.
	Queue string
	// Drivers are additional drivers besides Log.
	// Importing the package of one adds it. Append one of the app's own, which
	// replaces an imported one with its name.
	Drivers []Driver
	// Transport replaces the default sender with a custom Transport. Whoever sets it
	// closes it.
	Transport Transport
	// Logger is used by the Log driver and for the failures of a provider. Nil uses
	// slog.Default().
	Logger *slog.Logger
}

var module = origo.Register(origo.Module[Config, *state]{
	Name:    "sms",
	Default: Config{Driver: Log, Timeout: DefaultTimeout},
	Env: func(c *Config, env *origo.Env) {
		c.Driver = env.String("DRIVER", c.Driver)
		c.URL = env.String("URL", c.URL)
		c.From = env.String("FROM", c.From)
		c.AlwaysTo = env.String("ALWAYS_TO", c.AlwaysTo)
		c.Timeout = env.Duration("TIMEOUT", c.Timeout)
		c.Queue = env.String("QUEUE", c.Queue)
		for _, name := range env.List("SENDERS") {
			if c.Senders == nil {
				c.Senders = map[string]SenderConfig{}
			}
			prefix := strings.ToUpper(name) + "_"
			sc := c.Senders[name]
			sc.Driver = env.String(prefix+"DRIVER", sc.Driver)
			sc.URL = env.String(prefix+"URL", sc.URL)
			sc.From = env.String(prefix+"FROM", sc.From)
			c.Senders[name] = sc
		}
	},
	Validate: validate,
	Start:    start,
	Setup:    setup,
	Stop:     stop,
	Deploy:   deploy,
	Describe: describe,
})

type sender struct {
	transport Transport
	closer    io.Closer
	from      string
	desc      string
}

type state struct {
	defaultSender sender
	senders       map[string]sender
	alwaysTo      string
	timeout       time.Duration
	logger        *slog.Logger
	queue         string
	queued        bool // the app has a queue channel, set by setup
}

// defaultSender returns the configuration of the default sender.
func (c Config) defaultSender() SenderConfig {
	return SenderConfig{Driver: cmp.Or(c.Driver, Log), URL: c.URL, From: c.From, Transport: c.Transport}
}

func (c Config) driver(name string) (Driver, bool) {
	i := slices.IndexFunc(c.Drivers, func(d Driver) bool { return d.Name == name })
	if i < 0 {
		return Driver{}, false
	}
	return c.Drivers[i], true
}

func validSenderName(name string) bool {
	return name != "" && len(name) <= 32 && name[0] >= 'a' && name[0] <= 'z' &&
		strings.Trim(name, "abcdefghijklmnopqrstuvwxyz0123456789_") == ""
}

func validate(cfg Config) error {
	var errs []error
	if cfg.Timeout < 0 {
		errs = append(errs, errors.New("SMS_TIMEOUT must not be negative"))
	}
	if cfg.AlwaysTo != "" {
		if _, err := Normalize(cfg.AlwaysTo); err != nil {
			errs = append(errs, errors.New("SMS_ALWAYS_TO must be a phone number with its country code, such as +15555550123"))
		}
	}
	errs = append(errs, validateSender("SMS_", cfg.defaultSender(), cfg))
	for _, name := range slices.Sorted(maps.Keys(cfg.Senders)) {
		if !validSenderName(name) {
			errs = append(errs, fmt.Errorf("sender name %q must be lower case letters, digits and _, starting with a letter, at most 32 bytes", name))
			continue
		}
		errs = append(errs, validateSender("SMS_"+strings.ToUpper(name)+"_", cfg.Senders[name], cfg))
	}
	return errors.Join(errs...)
}

func validateSender(prefix string, sc SenderConfig, cfg Config) error {
	if _, err := normalizeFrom(sc.From); err != nil {
		return fmt.Errorf("%sFROM %w", prefix, err)
	}
	if sc.Transport != nil || sc.Driver == Log {
		return nil
	}
	if sc.Driver == "" {
		return fmt.Errorf("%sDRIVER is not set", prefix)
	}
	d, ok := cfg.driver(sc.Driver)
	if !ok {
		names := []string{Log}
		for _, d := range cfg.Drivers {
			names = append(names, d.Name)
		}
		return fmt.Errorf("%sDRIVER is an unknown driver (available: %s); %s", prefix, strings.Join(names, ", "), drivers.Import("sms", sc.Driver, "telnyx", "twilio"))
	}
	if d.Open == nil {
		return fmt.Errorf("%sDRIVER: driver %q has nil Open", prefix, d.Name)
	}
	if d.Validate != nil {
		if err := d.Validate(sc.URL); err != nil {
			return fmt.Errorf("%sURL: %w", prefix, err)
		}
	}
	if sc.URL == "" {
		return fmt.Errorf("%sURL is not set, and driver %q needs it", prefix, d.Name)
	}
	return nil
}

func start(cfg Config) (*state, error) {
	st := &state{
		senders: make(map[string]sender, len(cfg.Senders)),
		timeout: cmp.Or(cfg.Timeout, DefaultTimeout),
		logger:  cmp.Or(cfg.Logger, slog.Default()),
		queue:   cfg.Queue,
	}
	if cfg.AlwaysTo != "" {
		to, err := Normalize(cfg.AlwaysTo)
		if err != nil {
			return nil, err
		}
		st.alwaysTo = to
	}
	var err error
	if st.defaultSender, err = open(cfg.defaultSender(), cfg, st.logger); err != nil {
		return nil, err
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Senders)) {
		sc := cfg.Senders[name]
		sc.From = cmp.Or(sc.From, cfg.From)
		s, err := open(sc, cfg, st.logger)
		if err != nil {
			return nil, errors.Join(fmt.Errorf("sender %s: %w", name, err), stop(context.Background(), st))
		}
		st.senders[name] = s
	}
	return st, nil
}

func open(sc SenderConfig, cfg Config, logger *slog.Logger) (sender, error) {
	from, err := normalizeFrom(sc.From)
	if err != nil {
		return sender{}, fmt.Errorf("the sender %w", err)
	}
	switch {
	case sc.Transport != nil:
		return sender{transport: sc.Transport, from: from, desc: "custom"}, nil
	case sc.Driver == Log:
		return sender{transport: logTransport{logger}, from: from, desc: Log}, nil
	}
	d, ok := cfg.driver(sc.Driver)
	if !ok {
		return sender{}, errors.New("unknown driver")
	}
	tr, err := d.Open(sc.URL)
	if err != nil {
		return sender{}, err
	}
	closer, _ := tr.(io.Closer)
	return sender{transport: tr, closer: closer, from: from, desc: d.Name}, nil
}

func stop(_ context.Context, st *state) error {
	var errs []error
	if c := st.defaultSender.closer; c != nil {
		errs = append(errs, c.Close())
	}
	for _, name := range slices.Sorted(maps.Keys(st.senders)) {
		if c := st.senders[name].closer; c != nil {
			errs = append(errs, c.Close())
		}
	}
	return errors.Join(errs...)
}

func describe(st *state) string {
	if len(st.senders) == 0 {
		return st.defaultSender.desc
	}
	return st.defaultSender.desc + " (senders: " + strings.Join(slices.Sorted(maps.Keys(st.senders)), ", ") + ")"
}

func deploy(cfg Config) []string {
	var warns []string
	if cfg.AlwaysTo != "" {
		warns = append(warns, "SMS_ALWAYS_TO is set: every text message goes to a single number")
	}
	check := func(prefix string, sc SenderConfig) {
		if sc.Transport != nil {
			return
		}
		if sc.Driver == Log {
			warns = append(warns, prefix+"DRIVER uses the log driver: text messages are logged instead of delivered")
			return
		}
		// A parameter in the URL names what picks the sender, such as a messaging profile.
		if cmp.Or(sc.From, cfg.From) == "" && !strings.Contains(sc.URL, "?") {
			warns = append(warns, prefix+"FROM is not set: messages without an explicit From will fail")
		}
		if d, ok := cfg.driver(sc.Driver); ok && d.Deploy != nil {
			for _, w := range d.Deploy(sc.URL) {
				warns = append(warns, prefix+"DRIVER: "+w)
			}
		}
	}
	check("SMS_", cfg.defaultSender())
	for _, name := range slices.Sorted(maps.Keys(cfg.Senders)) {
		check("SMS_"+strings.ToUpper(name)+"_", cfg.Senders[name])
	}
	return warns
}

// Pending is a text message with its recipient, before the text. It is immutable: every
// method returns a new copy.
type Pending struct {
	sender string
	from   string
	to     string
	delay  time.Duration
}

// To starts a text message to phone, a number with its country code: Normalize says
// which forms it takes.
func To(phone string) Pending { return Pending{to: phone} }

// Use starts a text message sent through the named sender from Config.Senders:
//
//	err := sms.Use("alerts").To(phone).Send(ctx, sms.Text("The deploy finished."))
func Use(sender string) Pending { return Pending{sender: sender} }

// To sets the recipient of p.
func (p Pending) To(phone string) Pending {
	p.to = phone
	return p
}

// Use sends p through the named sender from Config.Senders.
func (p Pending) Use(sender string) Pending {
	p.sender = sender
	return p
}

// From sets the number, short code or alphanumeric sender ID that p comes from, instead
// of that of its sender or SMS_FROM.
func (p Pending) From(from string) Pending {
	p.from = from
	return p
}

// Texter is what a text message says. Text is one, and a type of the app can be, which may
// add ShouldQueue.
type Texter interface {
	Text() string
}

// Text is a Texter that says what it holds.
type Text string

// Text implements Texter.
func (t Text) Text() string { return string(t) }

// Send delivers m and returns once the provider accepted it, or leaves it to a worker of
// origo/queue when m says so with ShouldQueue.
//
// A command returns the error as it is. A number without a country code, or one that the
// provider says is not valid, is invalid input, 400 on HTTP, and a provider that is down is
// 503. Any other failure is an internal error, such as a wrong key or a recipient who opted
// out: errors.Is(err, ErrRejected) finds the latter. Clients never see what the provider
// answered.
//
// Send does not try again. An error that is not Permanent may go away with another Send,
// which can deliver the text twice when the first answer was lost.
func (p Pending) Send(ctx context.Context, m Texter) error { return p.deliver(ctx, m, true) }

// SendNow is Send without the queue, also for a message with ShouldQueue. It returns the
// error of the provider, and does not wait for the transaction of ctx.
func (p Pending) SendNow(ctx context.Context, m Texter) error { return p.deliver(ctx, m, false) }

func (p Pending) deliver(ctx context.Context, m Texter, mayQueue bool) error {
	st, err := module.From(ctx)
	if err != nil {
		return err
	}
	if m == nil {
		return &Error{Kind: ErrInvalidMessage, Detail: "the message is nil"}
	}
	s, msg, err := st.build(p, m.Text())
	if err != nil {
		return err
	}
	if mayQueue && p.queues(m) {
		return st.enqueue(ctx, p, s, msg)
	}
	return st.sendNow(ctx, s, msg)
}

func (st *state) sender(name string) (sender, error) {
	if name == "" {
		return st.defaultSender, nil
	}
	s, ok := st.senders[name]
	if !ok {
		return sender{}, &Error{Kind: ErrUnknownSender, Detail: fmt.Sprintf("sender %q is not configured", name)}
	}
	return s, nil
}

// build returns the validated message of p and the sender that delivers it.
func (st *state) build(p Pending, text string) (sender, Message, error) {
	s, err := st.sender(p.sender)
	if err != nil {
		return sender{}, Message{}, err
	}
	msg := Message{ID: uuid.NewV7().String(), From: s.from, Text: text}
	if p.from != "" {
		if msg.From, err = normalizeFrom(p.from); err != nil {
			return sender{}, Message{}, &Error{Kind: ErrInvalidMessage, Detail: "the sender " + err.Error()}
		}
	}
	if msg.To, err = Normalize(p.to); err != nil {
		return sender{}, Message{}, err
	}
	if err := checkText(text); err != nil {
		return sender{}, Message{}, err
	}
	return s, msg, nil
}

// sendNow is send for a caller that waits. It logs why the provider failed, since the
// public error that origo shows for it hides the cause from the log too.
func (st *state) sendNow(ctx context.Context, s sender, msg Message) error {
	err := st.send(ctx, s, msg)
	if e, ok := errors.AsType[*Error](err); ok && e.unavailable() {
		st.logger.ErrorContext(ctx, "sms: the provider failed", "id", msg.ID, "error", err)
	}
	return err
}

func (st *state) send(ctx context.Context, s sender, msg Message) error {
	msg.To = cmp.Or(st.alwaysTo, msg.To)
	ctx, cancel := context.WithTimeout(ctx, st.timeout)
	defer cancel()
	err := s.transport.Send(ctx, msg)
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*Error](err); ok {
		return err
	}
	return &Error{Kind: ErrDelivery, Err: err}
}
