// Package manifest describes a built origo app as deterministic, versioned JSON:
// its commands, their bindings on each channel, the inputs, outputs and errors each
// channel sees, and the events clients can subscribe to. The origo package serves
// it through the route:list, route:show and manifest:dump commands of every app.
//
// A manifest holds no environment values and no machine paths: At is the file name
// and line that registered a command, as in build errors.
package manifest

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"reflect"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

// SchemaVersion is the version of the manifest format. A change that older readers
// cannot read increments it.
const SchemaVersion = 1

// Revision counts what Build has added since version 1 that older readers ignore.
// A reader that needs an addition checks the manifest's Revision, which is absent
// in one from origo v0.4.0 or older. Revision 1 added the fields of an error, file,
// undocumented, shared and null.
const Revision = 1

// CallChannel names the direct Call view, which Info.Views yields as "".
const CallChannel = "call"

// Manifest describes one built app.
type Manifest struct {
	SchemaVersion int                     `json:"schemaVersion"`
	Revision      int                     `json:"revision,omitzero"`
	Origo         string                  `json:"origo"`
	App           App                     `json:"app"`
	Channels      []string                `json:"channels"`
	Modules       []string                `json:"modules"`
	Commands      []*Command              `json:"commands"`
	Mounts        []*Mount                `json:"mounts,omitzero"`
	Events        []*Event                `json:"events"`
	Defs          map[string]*core.Schema `json:"$defs,omitzero"`
	// Shared is the package of each $def whose name other packages use too. Their
	// types are $defs with the package in the name, such as "admin.Todo".
	Shared map[string]string `json:"shared,omitzero"`
}

// App is the application's own identity.
type App struct {
	Name    string `json:"name,omitzero"`
	Version string `json:"version,omitzero"`
}

// Mount is an HTTP handler that is no command: one of web.Config.Mounts, or one a
// module adds.
type Mount struct {
	Path   string `json:"path"`
	Module string `json:"module,omitzero"`
}

// Command is one registered command, or the authorizer of a subscription.
type Command struct {
	// ID names the command in this manifest: its function, with "#2", "#3", ... for
	// later registrations of the same function, or its first binding.
	ID          string   `json:"id"`
	Func        string   `json:"func,omitzero"`
	At          string   `json:"at"`
	Summary     string   `json:"summary,omitzero"`
	Description string   `json:"description,omitzero"`
	OperationID string   `json:"operationId,omitzero"`
	Tags        []string `json:"tags,omitzero"`
	Stream      bool     `json:"stream,omitzero"`
	Raw         bool     `json:"raw,omitzero"`
	// Undocumented is a command that web.Undocumented leaves out of the OpenAPI document.
	Undocumented bool                `json:"undocumented,omitzero"`
	Listens      []string            `json:"listens,omitzero"`
	Bindings     map[string]Binding  `json:"bindings"`
	Inputs       map[string]*Input   `json:"inputs,omitzero"`
	Output       *Output             `json:"output,omitzero"`
	Errors       map[string][]*Error `json:"errors,omitzero"`
}

// Binding is where a channel exposes a command.
type Binding struct {
	Method  string `json:"method,omitzero"`
	Address string `json:"address"`
}

// String is the binding as it is registered, such as "POST /todos".
func (b Binding) String() string { return strings.TrimSpace(b.Method + " " + b.Address) }

// Input is what one channel accepts.
type Input struct {
	Schema  *core.Schema `json:"schema"`
	Outside []Outside    `json:"outside,omitzero"`
	// Locations is where the channel reads each field of Schema whose tag names
	// one, such as "query", "path=id" or "field=3"; a field without is in the
	// channel's default place, such as the HTTP body.
	Locations map[string]string `json:"locations,omitzero"`
	// Steps is what runs around the command on this channel, in order: Before
	// hooks, middleware and timeouts, then the resolvers its ext fields use.
	// diff ignores them: they change no client's contract.
	Steps []Step `json:"steps,omitzero"`
}

// Step is one Before hook, middleware, timeout or resolver of a view.
type Step struct {
	Kind string `json:"kind"`
	// Func is the Go function, empty for a function literal; a timeout's duration.
	Func    string `json:"func,omitzero"`
	At      string `json:"at"`
	Channel string `json:"channel,omitzero"`
	Ext     string `json:"ext,omitzero"`
	Type    string `json:"type,omitzero"`
}

// Outside is an input a channel reads from a header, cookie or flag.
type Outside struct {
	Kind     string `json:"kind"`
	Name     string `json:"name"`
	Required bool   `json:"required,omitzero"`
}

// Output is what a command returns, or each item a stream command sends.
type Output struct {
	Schema   *core.Schema `json:"schema,omitzero"`
	Headers  []string     `json:"headers,omitzero"`
	Statuses []int        `json:"statuses,omitzero"`
	// File is a result that HTTP sends as it is, with the command's Content-Type,
	// and not as JSON.
	File bool `json:"file,omitzero"`
}

// Error is a failure a channel can report.
type Error struct {
	Category string `json:"category"`
	Code     string `json:"code"`
	// Schema describes the failure's own fields, an object, if it has any.
	Schema *core.Schema `json:"schema,omitzero"`
}

// Event is an event clients can subscribe to, or that a command listens to.
type Event struct {
	Name      string       `json:"name"`
	Keyed     bool         `json:"keyed,omitzero"`
	Broadcast bool         `json:"broadcast,omitzero"` // published to the broker when dispatched
	Payload   *core.Schema `json:"payload,omitzero"`
	Subscribe string       `json:"subscribe,omitzero"` // ID of the authorizer
	Listeners []string     `json:"listeners,omitzero"`
}

// Schema is a JSON Schema, as in OpenAPI.
type Schema = core.Schema

// Source is what Build reads.
type Source struct {
	App     App
	Modules []string
	Mounts  []*Mount
	Built   *core.Built
}

// Build describes the app src.Built was built from.
func Build(src Source) *Manifest {
	b := src.Built
	k := channel.Key{}
	schemas := b.Schemas("#/$defs/").WithNulls()
	m := &Manifest{
		SchemaVersion: SchemaVersion,
		Revision:      Revision,
		Origo:         Version(),
		App:           src.App,
		Modules:       slices.Sorted(slices.Values(src.Modules)),
		Channels:      []string{},
		Commands:      []*Command{},
		Mounts:        src.Mounts,
		Events:        []*Event{},
	}
	for _, ch := range channel.Names {
		if b.HasChannel(k, ch) {
			m.Channels = append(m.Channels, ch)
		}
	}
	ids := newIDs()
	events := map[string]*Event{}
	event := func(name string) *Event {
		if events[name] == nil {
			events[name] = &Event{Name: name}
		}
		return events[name]
	}
	for _, info := range b.Commands {
		c := command(info, schemas, ids)
		m.Commands = append(m.Commands, c)
		for _, name := range c.Listens {
			e := event(name)
			e.Listeners = append(e.Listeners, c.ID)
		}
	}
	for _, sub := range b.Subscriptions {
		c := command(sub.Authorizer, schemas, ids)
		m.Commands = append(m.Commands, c)
		e := event(sub.Event)
		e.Keyed = sub.Keyed
		e.Payload = schemas.Type(sub.Payload)
		e.Subscribe = c.ID
	}
	// Listened and broadcast events carry their declaration too, not only
	// the subscribable ones.
	for _, d := range b.Events() {
		e := event(d.Name)
		e.Keyed, e.Broadcast = d.Keyed, d.Broadcast
		if e.Payload == nil {
			e.Payload = schemas.Type(d.Payload)
		}
	}
	slices.SortFunc(m.Commands, func(a, b *Command) int { return strings.Compare(a.ID, b.ID) })
	for _, name := range slices.Sorted(maps.Keys(events)) {
		e := events[name]
		slices.Sort(e.Listeners)
		m.Events = append(m.Events, e)
	}
	if defs := schemas.Named(); len(defs) > 0 {
		m.Defs = defs
		for name := range defs {
			first, ok := strings.CutPrefix(name, schemas.Package(name)+".")
			if !ok || defs[first] == nil {
				continue
			}
			if m.Shared == nil {
				m.Shared = map[string]string{}
			}
			m.Shared[first] = schemas.Package(first)
		}
	}
	return m
}

func command(info *core.Info, schemas *core.Schemas, ids *idSet) *Command {
	c := &Command{
		Func:        info.Func,
		At:          info.At,
		Summary:     info.Doc.Summary,
		Description: info.Doc.Description,
		OperationID: info.Doc.OperationID,
		Tags:        slices.Clone(info.Doc.Tags),
		Stream:      info.Stream,
		Raw:         info.RawHTTPHandler(channel.Key{}) != nil,
		Listens:     slices.Sorted(slices.Values(info.Events())),
		Bindings:    map[string]Binding{},
	}
	for _, ch := range channel.Names {
		if a := info.Address(ch); a != "" {
			c.Bindings[ch] = Binding{Method: info.Method(ch), Address: a}
		}
	}
	c.Undocumented, _ = channel.Setting[bool](info, channel.UndocumentedKey{})
	c.ID = ids.add(cmp.Or(info.Func, info.String()))
	if c.Raw {
		return c
	}
	for ch, v := range info.Views() {
		name := cmp.Or(ch, CallChannel)
		var fields []core.Field
		for _, f := range v.Fields {
			if f.Name != "" {
				fields = append(fields, f)
			}
		}
		in := &Input{Schema: schemas.Object(fields)}
		for _, f := range fields {
			if kind, value, ok := channel.Tag(f.Tag, ch); ok && ch != "" && kind != "" && kind != "-" {
				if in.Locations == nil {
					in.Locations = map[string]string{}
				}
				in.Locations[f.Name] = strings.TrimSuffix(kind+"="+value, "=")
			}
		}
		for _, s := range v.Steps() {
			in.Steps = append(in.Steps, Step{Kind: string(s.Kind), Func: s.Func, At: s.At, Channel: s.Channel, Ext: s.Ext, Type: s.Type})
		}
		for _, o := range v.Outside {
			if o.Channel == ch {
				in.Outside = append(in.Outside, Outside{Kind: o.Kind, Name: o.Name, Required: o.Field.Required})
			}
		}
		if c.Inputs == nil {
			c.Inputs = map[string]*Input{}
		}
		c.Inputs[name] = in
		var errs []*Error
		for _, e := range v.Errors {
			errs = append(errs, &Error{Category: string(e.Category), Code: e.Code, Schema: payload(e, schemas)})
		}
		slices.SortFunc(errs, func(a, b *Error) int {
			return cmp.Or(strings.Compare(a.Category, b.Category), strings.Compare(a.Code, b.Code))
		})
		if len(errs) > 0 {
			if c.Errors == nil {
				c.Errors = map[string][]*Error{}
			}
			c.Errors[name] = errs
		}
	}
	c.Output = output(info, schemas)
	return c
}

// payload describes the fields a failure adds to its code and message. A channel
// writes all of them, whatever their json options.
func payload(e *core.Error, schemas *core.Schemas) *core.Schema {
	fields := e.Body()
	if len(fields) == 0 {
		return nil
	}
	s := schemas.Object(fields)
	s.Required = nil
	for _, f := range fields {
		if f.Type.Kind() == reflect.Pointer {
			s.Properties[f.Name] = &core.Schema{OneOf: []*core.Schema{s.Properties[f.Name], {Type: "null"}}}
		}
		s.Required = append(s.Required, f.Name)
	}
	slices.Sort(s.Required)
	return s
}

func output(info *core.Info, schemas *core.Schemas) *Output {
	if info.Stream {
		return &Output{Schema: schemas.Type(info.Out)}
	}
	o := info.Output()
	if o == nil {
		return nil
	}
	out := &Output{Statuses: slices.Clone(o.Statuses)}
	if o.Result != nil {
		out.Schema = schemas.Type(o.Result)
	}
	for _, h := range o.Headers {
		out.Headers = append(out.Headers, h.Name)
		if strings.EqualFold(h.Name, "Content-Type") {
			out.File = o.Result == reflect.TypeFor[[]byte]() || o.Result == reflect.TypeFor[string]()
		}
	}
	if out.Schema == nil && out.Headers == nil && out.Statuses == nil {
		return nil
	}
	return out
}

// IDs returns the ID Build gives each registered command of b.
func IDs(b *core.Built) map[*core.Info]string {
	ids := newIDs()
	out := make(map[*core.Info]string, len(b.Commands))
	for _, info := range b.Commands {
		out[info] = ids.add(cmp.Or(info.Func, info.String()))
	}
	return out
}

// idSet gives each command a distinct ID in registration order.
type idSet struct{ seen map[string]int }

func newIDs() *idSet { return &idSet{seen: map[string]int{}} }

func (s *idSet) add(id string) string {
	s.seen[id]++
	if n := s.seen[id]; n > 1 {
		return id + "#" + strconv.Itoa(n)
	}
	return id
}

// Version is the version of origo the running binary was built with, or "(devel)".
func Version() string {
	const mod = "github.com/go-origo/origo"
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return "(devel)"
	}
	if bi.Main.Path == mod {
		return cmp.Or(bi.Main.Version, "(devel)")
	}
	for _, d := range bi.Deps {
		if d.Path == mod {
			if d.Replace != nil {
				return "(devel)"
			}
			return d.Version
		}
	}
	return "(devel)"
}

// Encode writes m as indented JSON with sorted object keys, so that the same app
// always produces the same bytes.
func (m *Manifest) Encode(w io.Writer) error { return encode(w, m) }

// EncodeCommand writes c as Encode would, with the named schemas of m it may
// reference, as {"command": ..., "$defs": ...}.
func (m *Manifest) EncodeCommand(w io.Writer, c *Command) error {
	return encode(w, struct {
		Command *Command           `json:"command"`
		Defs    map[string]*Schema `json:"$defs,omitzero"`
	}{c, m.Defs})
}

func encode(w io.Writer, v any) error {
	b, err := channel.MarshalJSON(v, json.Deterministic(true), jsontext.WithIndent("  "))
	if err != nil {
		return err
	}
	b = append(b, '\n')
	_, err = w.Write(b)
	return err
}

// Decode reads a manifest written by Encode. It rejects a manifest of another
// schemaVersion, which this version of origo cannot compare.
func Decode(r io.Reader) (*Manifest, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	var head struct {
		SchemaVersion int `json:"schemaVersion"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return nil, fmt.Errorf("manifest: %w", err)
	}
	if head.SchemaVersion != SchemaVersion {
		return nil, fmt.Errorf("manifest: schemaVersion %d is not supported by this origo, which reads version %d: regenerate it with manifest:dump", head.SchemaVersion, SchemaVersion)
	}
	m := &Manifest{}
	if err := channel.UnmarshalJSON(data, m); err != nil {
		return nil, fmt.Errorf("manifest: %w", err)
	}
	if slices.Contains(m.Commands, nil) || slices.Contains(m.Events, nil) || slices.Contains(m.Mounts, nil) {
		return nil, errors.New("manifest: a command, event or mount is null: regenerate it with manifest:dump")
	}
	return m, nil
}

// Find returns the commands ref names: by ID, by a binding such as "POST /todos" or
// "todo create", or by the end of the ID or function name, such as "Service.Create"
// or the "todos.Service.List#2" route:list shows.
func (m *Manifest) Find(ref string) []*Command {
	ref = strings.TrimSpace(ref)
	for _, c := range m.Commands {
		if c.ID == ref {
			return []*Command{c}
		}
	}
	var found []*Command
	for _, c := range m.Commands {
		if slices.ContainsFunc(slices.Collect(maps.Values(c.Bindings)), func(b Binding) bool {
			return b.Address == ref || b.String() == ref
		}) {
			found = append(found, c)
		}
	}
	if len(found) > 0 {
		return found
	}
	for _, c := range m.Commands {
		if endsWith(c.ID, ref) || c.Func != "" && endsWith(c.Func, ref) {
			found = append(found, c)
		}
	}
	return found
}

// endsWith reports whether name ends with ref at a package or selector boundary.
func endsWith(name, ref string) bool {
	return strings.HasSuffix(name, "."+ref) || strings.HasSuffix(name, "/"+ref)
}
