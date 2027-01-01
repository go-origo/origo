package log

import (
	"cmp"
	"context"
	"log/slog"
	"net/url"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

// handler adds the attributes of ctx to each record, at the top level even when
// the logger has groups: it keeps the handler from before the first group and
// repeats what followed on top of the attributes.
type handler struct {
	next      slog.Handler
	ungrouped slog.Handler
	grouped   []func(slog.Handler) slog.Handler
	// top are the attributes the logger has at the top level.
	top []slog.Attr
	// packages, when not nil, lets Handle drop a record that no channel keeps
	// before it does any work. minBase is the lowest base of the channels.
	packages *packageCache
	minBase  slog.Level
}

func newHandler(next slog.Handler) handler { return handler{next: next, ungrouped: next} }

func (h handler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h handler) Handle(ctx context.Context, record slog.Record) error {
	// Only the levels of the configuration: the handler of a driver may enable
	// more once it has attributes or a group.
	if h.packages != nil && record.Level < h.packages.level(record.PC, h.minBase) {
		return nil
	}
	record = sameCommand(ctx, record)
	attrs := h.attrs(ctx, record)
	switch {
	case len(attrs) == 0:
		return h.next.Handle(ctx, record)
	case len(h.grouped) == 0:
		record = record.Clone()
		record.AddAttrs(attrs...)
		return h.next.Handle(ctx, record)
	}
	next := h.ungrouped.WithAttrs(attrs)
	for _, apply := range h.grouped {
		next = apply(next)
	}
	return next.Handle(ctx, record)
}

func (h handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(h.grouped) > 0 {
		return h.group(func(next slog.Handler) slog.Handler { return next.WithAttrs(attrs) })
	}
	h.next = h.next.WithAttrs(attrs)
	h.ungrouped = h.next
	h.top = append(slices.Clip(h.top), attrs...)
	return h
}

func (h handler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	return h.group(func(next slog.Handler) slog.Handler { return next.WithGroup(name) })
}

func (h handler) group(apply func(slog.Handler) slog.Handler) slog.Handler {
	h.next = apply(h.next)
	h.grouped = append(slices.Clip(h.grouped), apply)
	return h
}

// lineKeys are the keys that each line has in one of the formats.
var lineKeys = []string{slog.TimeKey, slog.LevelKey, slog.MessageKey, "message"}

// attrs returns what With added to ctx, then the command, channel and request of
// ctx, without the keys that the line already has: many parsers would read the
// last value of a repeated key.
func (h handler) attrs(ctx context.Context, record slog.Record) []slog.Attr {
	if ctx == nil {
		return nil
	}
	attrs := slices.Clone(from(ctx).attrs)
	add := func(key, value string) {
		if value != "" && indexAttr(attrs, key) < 0 {
			attrs = append(attrs, slog.String(key, value))
		}
	}
	if running := core.Current(ctx); running.Command != nil {
		add("command", commandName(running.Command))
		add("channel", running.Channel)
	}
	add("request_id", channel.RequestID(ctx))
	if len(attrs) == 0 {
		return nil
	}
	return slices.DeleteFunc(attrs, func(a slog.Attr) bool {
		if slices.Contains(lineKeys, a.Key) || slices.ContainsFunc(h.top, func(own slog.Attr) bool { return hasKey(own, a.Key) }) {
			return true
		}
		found := false
		if len(h.grouped) == 0 {
			record.Attrs(func(own slog.Attr) bool {
				found = hasKey(own, a.Key)
				return !found
			})
		}
		return found
	})
}

// hasKey reports whether a writes key next to it: a group without a key puts its
// members there.
func hasKey(a slog.Attr, key string) bool {
	if group, ok := inline(a); ok {
		return slices.ContainsFunc(group, func(m slog.Attr) bool { return hasKey(m, key) })
	}
	return a.Key == key
}

// inline returns the members of a when it is a group without a key.
func inline(a slog.Attr) ([]slog.Attr, bool) {
	if a.Key != "" {
		return nil, false
	}
	v := a.Value.Resolve()
	if v.Kind() != slog.KindGroup {
		return nil, false
	}
	return v.Group(), true
}

// sameCommand gives a line of origo about the running command, such as "command
// failed", the name that the command has on its other lines instead of its address.
func sameCommand(ctx context.Context, record slog.Record) slog.Record {
	running := core.Current(ctx).Command
	if running == nil {
		return record
	}
	found := false
	record.Attrs(func(a slog.Attr) bool {
		found = isAddress(a, running)
		return !found
	})
	if !found {
		return record
	}
	out := slog.NewRecord(record.Time, record.Level, record.Message, record.PC)
	record.Attrs(func(a slog.Attr) bool {
		if isAddress(a, running) {
			a.Value = slog.StringValue(commandName(running))
		}
		out.AddAttrs(a)
		return true
	})
	return out
}

func isAddress(a slog.Attr, c *core.Info) bool {
	return a.Key == "command" && a.Value.Kind() == slog.KindString && a.Value.String() == c.String()
}

// commandName is the function of the command, such as "orders.Place", or its
// address when that is a function literal.
func commandName(c *core.Info) string {
	return cmp.Or(c.Func[strings.LastIndexByte(c.Func, '/')+1:], c.String())
}

// levels keeps the records of one channel that reach its level, or the level of
// the package that logged them.
type levels struct {
	slog.Handler
	base     slog.Level
	lowest   slog.Level    // of base and packages
	packages *packageCache // nil without Config.Levels
}

func (h levels) Enabled(ctx context.Context, level slog.Level) bool {
	return level >= h.lowest && h.Handler.Enabled(ctx, level)
}

func (h levels) Handle(ctx context.Context, record slog.Record) error {
	if h.packages != nil && record.Level < h.packages.level(record.PC, h.base) {
		return nil
	}
	return h.Handler.Handle(ctx, record)
}

func (h levels) WithAttrs(attrs []slog.Attr) slog.Handler {
	h.Handler = h.Handler.WithAttrs(attrs)
	return h
}

func (h levels) WithGroup(name string) slog.Handler {
	h.Handler = h.Handler.WithGroup(name)
	return h
}

// packageCache keeps the entry of Config.Levels for each place that logs, since
// finding its package is slow. All the channels share it.
type packageCache struct {
	levels map[string]slog.Level
	byPC   sync.Map // of uintptr to override
}

// override is the level of a package, when it has one.
type override struct {
	level slog.Level
	ok    bool
}

// level returns the level of the package that logs at pc, or base without one.
func (c *packageCache) level(pc uintptr, base slog.Level) slog.Level {
	v, found := c.byPC.Load(pc)
	if !found {
		v, _ = c.byPC.LoadOrStore(pc, c.find(callerPackage(pc)))
	}
	if o := v.(override); o.ok {
		return o.level
	}
	return base
}

// find returns the longest entry that is pkg or its last segments.
func (c *packageCache) find(pkg string) override {
	var out override
	longest := 0
	for name, l := range c.levels {
		if len(name) > longest && (pkg == name || strings.HasSuffix(pkg, "/"+name)) {
			out, longest = override{l, true}, len(name)
		}
	}
	return out
}

// callerPackage returns the import path of the function at pc, or "".
func callerPackage(pc uintptr) string {
	if pc == 0 {
		return ""
	}
	frame, _ := runtime.CallersFrames([]uintptr{pc}).Next()
	// The type arguments of a generic function may name other packages.
	name, _, _ := strings.Cut(frame.Function, "[")
	slash := strings.LastIndexByte(name, '/')
	if dot := strings.IndexByte(name[slash+1:], '.'); dot >= 0 {
		name = name[:slash+1+dot]
	}
	// The compiler writes a dot in the last segment as %2e.
	if path, err := url.PathUnescape(name); err == nil {
		return path
	}
	return name
}

// ownKeys writes a top-level attribute of a logger or line under another name
// when it has one of lineKeys. What With added never has one.
type ownKeys struct{ slog.Handler }

func (h ownKeys) Handle(ctx context.Context, record slog.Record) error {
	found := false
	record.Attrs(func(a slog.Attr) bool {
		found = needsRename(a)
		return !found
	})
	if found {
		out := slog.NewRecord(record.Time, record.Level, record.Message, record.PC)
		record.Attrs(func(a slog.Attr) bool {
			out.AddAttrs(rename(a))
			return true
		})
		record = out
	}
	return h.Handler.Handle(ctx, record)
}

func (h ownKeys) WithAttrs(attrs []slog.Attr) slog.Handler {
	if slices.ContainsFunc(attrs, needsRename) {
		attrs = renameAll(attrs)
	}
	return ownKeys{h.Handler.WithAttrs(attrs)}
}

// WithGroup returns the wrapped handler's: in a group, no key is one of the line.
func (h ownKeys) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	return h.Handler.WithGroup(name)
}

// needsRename also reports each attribute without a key: the members of such a
// group are at the top level.
func needsRename(a slog.Attr) bool { return a.Key == "" || slices.Contains(lineKeys, a.Key) }

func rename(a slog.Attr) slog.Attr {
	if group, ok := inline(a); ok {
		a.Value = slog.GroupValue(renameAll(group)...)
	} else if slices.Contains(lineKeys, a.Key) {
		a.Key = "attr." + a.Key
	}
	return a
}

func renameAll(attrs []slog.Attr) []slog.Attr {
	out := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		out[i] = rename(a)
	}
	return out
}

func jsonAttr(groups []string, a slog.Attr) slog.Attr {
	if len(groups) > 0 {
		return a
	}
	switch a.Key {
	case slog.TimeKey:
		if a.Value.Kind() == slog.KindTime {
			a.Value = slog.TimeValue(a.Value.Time().UTC())
		}
	case slog.LevelKey:
		if level, ok := a.Value.Any().(slog.Level); ok {
			a.Value = slog.StringValue(levelName(level))
		}
	case slog.MessageKey:
		a.Key = "message"
	}
	return a
}

func levelName(level slog.Level) string {
	switch {
	case level < slog.LevelInfo:
		return "debug"
	case level < slog.LevelWarn:
		return "info"
	case level < slog.LevelError:
		return "warning"
	}
	return "error"
}
