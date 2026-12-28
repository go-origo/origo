package core

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/openapi"
)

type registeredType struct {
	schema *Schema
	at     string
}

// Type describes a type that reads its own text or JSON.
func (e *Ext[S]) Type[T any](schema Schema) {
	n := e.change()
	t := reflect.TypeFor[T]()
	switch prev, exists := n.types[t]; {
	case exists:
		n.fail("the type %v is already registered at %s", t, prev.at)
	case t != timeT && t != durationT && !reads(t):
		n.fail("the type %v must read its own text or JSON", t)
	default:
		n.types[t] = registeredType{schema: cloneSchema(&schema), at: n.caller()}
	}
}

// Rule adds validate:"name" and validate:"name=arg", for fields of type T.
func (e *Ext[S]) Rule[T any](name string, check func(v T, arg string) error) {
	n := e.change()
	if check == nil {
		n.fail("the rule %q has a nil check", name)
		return
	}
	_, builtin := builtinRules[name]
	if name == "" || builtin {
		n.fail("the rule %q can't be added: it has no name, or it already exists", name)
		return
	}
	t := reflect.TypeFor[T]()
	byType := n.rules[name]
	if prev, exists := byType[t]; exists {
		n.fail("the rule %q for %v is already registered at %s", name, t, prev.at)
		return
	}
	if byType == nil {
		byType = make(map[reflect.Type]customRule)
		n.rules[name] = byType
	}
	byType[t] = customRule{at: n.caller(), check: func(v any, arg string) error { return check(v.(T), arg) }}
}

// OnBuild checks each command during Build. Returning an error stops Build.
// Calling Build, Commands, or web.Spec on the same app from the hook deadlocks
// on the in-progress Build. Use the supplied Info to inspect the command.
//
// The hook also sees the commands that modules bind, such as the job "mail.deliver" of
// origo/mail, which the app cannot change: a check of who may call a command looks only at
// those that Info.For finds on a channel of clients, such as "http".
func (e *Ext[S]) OnBuild(f func(*Info) error) {
	n := e.change()
	if f == nil {
		n.fail("OnBuild hook is nil")
		return
	}
	n.onBuild = append(n.onBuild, f)
}

// OnOpenAPI changes the document once it is complete. The hook runs during Build
// and must not call Build, Commands, or web.Spec re-entrantly.
func (e *Ext[S]) OnOpenAPI(f func(*openapi.Document)) {
	n := e.change()
	if f == nil {
		n.fail("OnOpenAPI hook is nil")
		return
	}
	n.openapi = append(n.openapi, f)
}

// Built is what a channel gets from Build: the commands and subscriptions connected to it.
type Built struct {
	Commands      []*Info
	Subscriptions []*Subscription
	s             *shared
}

// EditOpenAPI runs the functions given to OnOpenAPI.
func (b *Built) EditOpenAPI(doc *openapi.Document) {
	for _, f := range b.s.openapi {
		f(doc)
	}
}

// All returns every command of the app, including those not connected to
// this channel, in registration order.
func (b *Built) All(_ channel.Key) []*Info {
	return slices.Clone(b.s.cmds)
}

// HasChannel reports whether the named channel is attached to this app.
func (b *Built) HasChannel(_ channel.Key, name string) bool {
	return b.s.channelNames[name] != nil
}

// QueueListeners sets the function with which Dispatch queues the event listeners that
// have a Queue address.
func (b *Built) QueueListeners(_ channel.Key, enqueue func(ctx context.Context, listener *Info, in any) error) {
	b.s.events.enqueue = enqueue
}

// Broker returns the application broker for client transports.
func (b *Built) Broker(_ channel.Key) Broker {
	return b.s.events.broker
}

// Clock returns the app's clock, nil for the wall clock. A channel puts it, under
// channel.ClockKey, in the ctx of callbacks that are not invocations.
func (b *Built) Clock(_ channel.Key) func() time.Time {
	clock, _ := b.s.values[channel.ClockKey{}].(func() time.Time)
	return clock
}

// Build validates the app and attaches its channels once. Build hooks and
// channel attachment must use the metadata supplied to them during Build.
// Calling Build, Commands, or web.Spec on the same app from an OnBuild hook
// deadlocks on the in-progress Build.
func (c *Core[S]) Build() error {
	if c == nil || c.n == nil {
		return errors.New("origo: this app was not made by New")
	}
	s := c.n.shared
	if s.setupDepth > 0 {
		return errors.New("origo: cannot call Build inside Setup or Chain")
	}
	s.buildOnce.Do(func() {
		defer s.done.Store(true)
		defer func() {
			if p := recover(); p != nil {
				s.buildErr = fmt.Errorf("origo: panic during Build: %v\n%s", p, debug.Stack())
			}
		}()
		s.frozen.Store(true)
		s.buildErr = s.build()
	})
	return s.buildErr
}

// Commands builds the app and returns a copy of the command list.
// Calling Commands from an OnBuild hook on the same app deadlocks.
func (c *Core[S]) Commands() []*Info {
	if c.Build() != nil || !c.n.done.Load() {
		return nil
	}
	return slices.Clone(c.n.cmds)
}

// BuiltApp builds the app and returns every command and subscription, connected to
// a channel or not, for first-party tools that describe the whole app. Its name
// differs from Built so that an app type declaring its own Built method keeps it.
func (c *Core[S]) BuiltApp(_ channel.Key) (*Built, error) {
	if err := c.Build(); err != nil {
		return nil, err
	}
	s := c.n.shared
	return &Built{Commands: slices.Clone(s.cmds), Subscriptions: slices.Clone(s.subs), s: s}, nil
}

// Channel builds the app and retrieves a configured channel by name.
func (c *Core[S]) Channel(_ channel.Key, name string) (Channel, error) {
	if err := c.Build(); err != nil {
		return nil, err
	}
	if ch := c.n.channelNames[name]; ch != nil {
		return ch, nil
	}
	return nil, fmt.Errorf("origo: the app has no channel %q", name)
}

// Close stops the modules origo.New started for the app, such as database pools,
// once, in reverse start order. Call it after every Exec, Call and request has
// returned; later and concurrent calls return the first result. origo.Run closes
// its app itself. An app with no modules to stop returns nil.
func (c *Core[S]) Close(ctx context.Context) error {
	return c.CloseApp(channel.Key{}, ctx)
}

// CloseApp is Close for first-party packages such as origotest, which must reach
// it even when the app type declares its own Close.
func (c *Core[S]) CloseApp(_ channel.Key, ctx context.Context) error {
	if c == nil || c.n == nil {
		return nil
	}
	if f, ok := c.n.values[channel.CloseKey{}].(func(context.Context) error); ok {
		return f(ctx)
	}
	return nil
}

func (s *shared) validateBuild() error {
	errs := slices.Clone(s.errs)
	for _, n := range s.nodes {
		if !n.closed {
			errs = append(errs, fmt.Errorf("%s: this chain isn't closed: add Command or Branch", n.at))
		}
		for _, m := range n.middlewares {
			if m.channel != "" && s.channelNames[m.channel] == nil {
				errs = append(errs, fmt.Errorf("%s: the app doesn't have the channel %s: enable it in origo.Config", m.at, strings.ToUpper(m.channel)))
			}
			var err error
			m.input, err = s.compileInput(m.in, false)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", m.at, err))
			}
		}
	}
	for _, b := range s.branches {
		hasCmd := slices.ContainsFunc(s.cmds, func(c *Info) bool { return slices.Contains(c.n.above(), b) })
		hasSub := slices.ContainsFunc(s.subs, func(sub *Subscription) bool { return slices.Contains(sub.Authorizer.n.above(), b) })
		if !hasCmd && !hasSub {
			errs = append(errs, fmt.Errorf("%s: this branch has no commands", b.at))
		}
	}
	for _, n := range s.nodes {
		for _, m := range n.middlewares {
			if m.channel == "" || s.channelNames[m.channel] == nil {
				continue
			}
			hasCmd := slices.ContainsFunc(s.cmds, func(c *Info) bool {
				return c.Address(m.channel) != "" && slices.Contains(c.n.above(), n)
			})
			hasSub := slices.ContainsFunc(s.subs, func(sub *Subscription) bool {
				return sub.Authorizer.Address(m.channel) != "" && slices.Contains(sub.Authorizer.n.above(), n)
			})
			if !hasCmd && !hasSub {
				ch := strings.ToUpper(m.channel)
				errs = append(errs, fmt.Errorf("%s: With%s has no %s commands", m.at, ch, ch))
			}
		}
	}
	for _, r := range s.resolverList {
		var err error
		r.input, err = s.compileInput(r.in, false)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: resolver %q: %w", r.at, r.key.ext, err))
		}
	}
	for _, r := range s.resolverList {
		var v View
		p := plan{s: s, view: &v}
		if err := p.resolver(r); err != nil {
			errs = append(errs, fmt.Errorf("%s: resolver %q: %w", r.at, r.key.ext, err))
		}
	}
	places := map[string]string{}
	for _, c := range s.cmds {
		if err := c.plan(); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", c.At, err))
		}
		for _, ch := range channel.Names {
			if _, exposed := c.n.address[ch]; !exposed {
				continue
			}
			if ch != "cron" {
				place := ch + " " + strings.TrimSpace(c.Method(ch)+" "+c.Address(ch))
				if prev, exists := places[place]; exists {
					errs = append(errs, fmt.Errorf("%s: %s is already used at %s", c.At, place, prev))
				} else {
					places[place] = c.At
				}
			}
			if s.channelNames[ch] == nil {
				errs = append(errs, fmt.Errorf("%s: the app doesn't have the channel %s: enable it in origo.Config", c.At, strings.ToUpper(ch)))
			}
		}
	}
	subPlaces := map[string]string{}
	for _, sub := range s.subs {
		c := sub.Authorizer
		if err := c.plan(); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", c.At, err))
		}
		for _, ch := range channel.Names {
			if _, exposed := c.n.address[ch]; !exposed {
				continue
			}
			place := ch + " " + c.Address(ch)
			if prev, exists := subPlaces[place]; exists {
				errs = append(errs, fmt.Errorf("%s: %s subscription is already used at %s", c.At, place, prev))
			} else {
				subPlaces[place] = c.At
			}
			if s.channelNames[ch] == nil {
				errs = append(errs, fmt.Errorf("%s: the app doesn't have the channel %s: enable it in origo.Config", c.At, strings.ToUpper(ch)))
			}
		}
	}
	if err := s.validateEvents(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// adoptSetupHooks makes the hooks that extensions left on an open chain in Setup run on every
// command. It waits for Build, since an extension may keep the chain and close it later.
func (s *shared) adoptSetupHooks() {
	for _, c := range s.nodes[:s.setupNodes] {
		root := c.parent
		hooks := len(c.middlewares) > 0 && len(c.address)+len(c.events)+len(c.meta) == 0 && c.doc.isZero()
		if hooks && !c.closed && root.parent == nil {
			root.middlewares, c.closed = append(root.middlewares, c.middlewares...), true
		}
	}
}

func (s *shared) build() error {
	s.adoptSetupHooks()
	if err := s.validateBuild(); err != nil {
		return err
	}
	var errs []error
	for _, cmd := range s.cmds {
		for _, hook := range s.onBuild {
			if err := hook(cmd); err != nil {
				if job := cmd.Address("queue"); job != "" {
					// At alone does not say which module bound a job.
					err = fmt.Errorf("job %q: %w", job, err)
				}
				errs = append(errs, fmt.Errorf("%s: %w", cmd.At, err))
			}
		}
	}
	for _, sub := range s.subs {
		for _, hook := range s.onBuild {
			if err := hook(sub.Authorizer); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", sub.Authorizer.At, err))
			}
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	for _, ch := range s.channels {
		b := &Built{s: s}
		for _, cmd := range s.cmds {
			if cmd.Address(ch.Name()) != "" {
				b.Commands = append(b.Commands, cmd)
			}
		}
		for _, sub := range s.subs {
			if sub.Authorizer.Address(ch.Name()) != "" {
				b.Subscriptions = append(b.Subscriptions, sub)
			}
		}
		if err := ch.Attach(channel.Key{}, b); err != nil {
			errs = append(errs, fmt.Errorf("attach %s: %w", ch.Name(), err))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	var mounters []channel.HTTPMounter
	for _, ch := range s.channels {
		if m, ok := ch.(channel.HTTPMounter); ok {
			mounters = append(mounters, m)
		}
	}
	for _, ch := range s.channels {
		if r, ok := ch.(channel.HTTPReceiver); ok {
			if err := r.Mount(channel.Key{}, slices.Clone(mounters)); err != nil {
				errs = append(errs, fmt.Errorf("mount on %s: %w", ch.Name(), err))
			}
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	s.onBuild = nil
	s.branches = nil
	s.nodes = nil
	s.listeners = nil
	return nil
}

// EventDecl is an event the app declares: one a command listens to, one
// clients may subscribe to, or one Config.Broadcast publishes.
type EventDecl struct {
	Name      string
	Keyed     bool
	Broadcast bool
	Payload   reflect.Type
	// At is where it was first declared.
	At string
}

// Events returns the events the app declares, sorted by name.
func (b *Built) Events() []EventDecl {
	ev := b.s.events
	if ev == nil {
		return nil
	}
	out := make([]EventDecl, 0, len(ev.definitions))
	for name, d := range ev.definitions {
		out = append(out, EventDecl{Name: name, Keyed: d.keyed, Broadcast: d.broadcast, Payload: d.payload, At: d.at})
	}
	slices.SortFunc(out, func(a, b EventDecl) int { return strings.Compare(a.Name, b.Name) })
	return out
}
