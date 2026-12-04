// Package cli is the command line channel. CLI("todo create") is "todo create --title Milk".
// Values without a flag fill the remaining fields in order: "todo create Milk" is the same.
// After "--", every argument is a value, even if it starts with "--".
package cli

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"fmt"
	"io"
	"os"
	"reflect"
	"slices"
	"strings"

	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/internal/channel"
)

// Config configures the command line channel.
type Config struct {
	Out io.Writer // default: os.Stdout
}

// CommandLine is the channel. Pass it to gowuwu.New.
type CommandLine struct {
	out  io.Writer
	cmds []*command
}

// New creates the command line channel.
func New(cfg Config) *CommandLine {
	if cfg.Out == nil {
		cfg.Out = os.Stdout
	}
	return &CommandLine{out: cfg.Out}
}

// Name returns "cli".
func (*CommandLine) Name() string { return "cli" }

type command struct {
	*gowuwu.Info
	words []string
	flags []flag
}

type flag struct {
	gowuwu.Field
	name    string
	outside bool // only from its own flag, never by position
	isBool  bool
	isSlice bool
}

func newFlag(f gowuwu.Field, name string, outside bool) flag {
	t := f.Type
	return flag{
		Field:   f,
		name:    name,
		outside: outside,
		isBool:  t.Kind() == reflect.Bool || (t.Kind() == reflect.Pointer && t.Elem().Kind() == reflect.Bool),
		isSlice: t.Kind() == reflect.Slice && t.Elem().Kind() != reflect.Uint8,
	}
}

// Attach plans every command. The core calls it once, at the end of Build.
func (c *CommandLine) Attach(_ channel.Key, b *gowuwu.Built) error {
	hasMCP := b.HasChannel(channel.Key{}, "mcp")
	var cmds []*command
	for _, info := range b.Commands {
		view, ok := info.For("cli")
		words := strings.Fields(info.Address("cli"))
		if !ok || len(words) == 0 {
			continue
		}
		if words[0] == "help" {
			return fmt.Errorf("%s: %q is reserved", info.At, "help")
		}
		if words[0] == "mcp" && hasMCP {
			return fmt.Errorf("%s: %q is reserved when the MCP channel is attached", info.At, "mcp")
		}
		own := map[string]int{}
		collectOwnFields(info.In, own)
		cmd := &command{Info: info, words: words}
		var ownFlags, mwFlags []flag
		for _, f := range view.Fields {
			if !f.Normal("cli") {
				continue
			}
			fl := newFlag(f, f.Name, false)
			if _, isOwn := own[f.Name]; isOwn {
				ownFlags = append(ownFlags, fl)
			} else {
				mwFlags = append(mwFlags, fl)
			}
		}
		slices.SortStableFunc(ownFlags, func(a, b flag) int {
			return cmp.Compare(own[a.Name], own[b.Name])
		})
		cmd.flags = slices.Concat(ownFlags, mwFlags)
		for _, o := range view.Outside {
			if o.Channel == "cli" {
				cmd.flags = append(cmd.flags, newFlag(o.Field, o.Name, true))
			}
		}
		seen := map[string]bool{"help": true, "h": true}
		for _, f := range cmd.flags {
			key := strings.ToLower(f.name)
			if seen[key] {
				return fmt.Errorf("%s: the flag --%s has two meanings, or is reserved: rename it", info.At, f.name)
			}
			seen[key] = true
		}
		cmds = append(cmds, cmd)
	}
	c.cmds = cmds
	return nil
}

func collectOwnFields(t reflect.Type, order map[string]int) {
	if t == nil || t.Kind() != reflect.Struct {
		return
	}
	for sf := range t.Fields() {
		name, _, _ := strings.Cut(sf.Tag.Get("json"), ",")
		if !sf.IsExported() && !sf.Anonymous {
			continue
		}
		if sf.Anonymous && sf.Type.Kind() == reflect.Struct && name == "" {
			collectOwnFields(sf.Type, order)
			continue
		}
		if name != "" && name != "-" {
			if _, exists := order[name]; !exists {
				order[name] = len(order)
			}
		}
	}
}

// Help answers "help", "--help" and "-h" for the app, for "todo" or for "todo create".
// It returns false when the arguments are not a help request, or name nothing known.
func (c *CommandLine) Help(_ channel.Key, args []string) bool {
	var show []*command
	switch {
	case len(args) > 0 && args[0] == "help":
		show = c.withPrefix(args[1:])
	default:
		cmd, rest := c.find(args)
		if cmd != nil {
			if cmd.helpAt(rest) < 0 {
				return false
			}
			show = []*command{cmd}
			break
		}
		at := slices.IndexFunc(args, func(a string) bool { return a == "--" || isHelp(a) })
		if at < 0 || !isHelp(args[at]) {
			return false
		}
		show = c.withPrefix(args[:at])
	}
	if len(show) == 0 {
		return false
	}
	usages := make([]string, len(show))
	width := 0
	for i, cmd := range show {
		usages[i] = cmd.usage()
		width = max(width, len(usages[i]))
	}
	var b strings.Builder
	b.WriteString("Commands:\n")
	for i, cmd := range show {
		fmt.Fprintf(&b, "  %-*s  %s\n", width, usages[i], cmd.Doc.Summary)
	}
	_, _ = io.WriteString(c.out, b.String()) // Help can only say true or false: a broken pipe is not a reason to run the command
	return true
}

func isHelp(a string) bool { return a == "--help" || a == "-h" }

// withPrefix returns the commands whose words start with prefix.
func (c *CommandLine) withPrefix(prefix []string) []*command {
	return slices.DeleteFunc(slices.Clone(c.cmds), func(x *command) bool {
		return len(x.words) < len(prefix) || !slices.Equal(x.words[:len(prefix)], prefix)
	})
}

// helpAt returns the index of a help flag in args, or -1. A help flag is not
// after "--", and is not the value of a flag before it.
func (cmd *command) helpAt(args []string) int {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--":
			return -1
		case isHelp(arg):
			return i
		}
		name, ok := strings.CutPrefix(arg, "--")
		if !ok || strings.Contains(name, "=") {
			continue
		}
		if f := cmd.lookup(name); f != nil && !f.isBool {
			i++ // the next argument is its value
		}
	}
	return -1
}

func (cmd *command) lookup(name string) *flag {
	for i := range cmd.flags {
		if cmd.flags[i].name == name {
			return &cmd.flags[i]
		}
	}
	return nil
}

func (cmd *command) usage() string {
	var s strings.Builder
	s.WriteString(strings.Join(cmd.words, " "))
	for _, f := range cmd.flags {
		if f.Required {
			s.WriteString(" --" + f.name + " ...")
		} else {
			s.WriteString(" [--" + f.name + "]")
		}
	}
	return s.String()
}

// find takes the longest name, and returns the other arguments.
func (c *CommandLine) find(args []string) (found *command, rest []string) {
	for _, cmd := range c.cmds {
		n := len(cmd.words)
		if n <= len(args) && slices.Equal(cmd.words, args[:n]) && (found == nil || n > len(found.words)) {
			found, rest = cmd, args[n:]
		}
	}
	return found, rest
}

// Main runs a command. It returns false for what it doesn't know.
func (c *CommandLine) Main(_ channel.Key, ctx context.Context, args []string) (bool, error) {
	cmd, rest := c.find(args)
	if cmd == nil {
		return false, nil
	}
	normal, outside, err := cmd.parse(rest)
	if err != nil {
		return true, err
	}
	out, err := cmd.Run(channel.Key{}, ctx, "cli", channel.Request{
		Outside: func(_, name string) ([]string, bool) {
			v, ok := outside[name]
			return v, ok
		},
		Read: func(field string) (channel.Raw, bool, error) {
			v, ok := normal[field]
			return v, ok, nil
		},
	})
	if err != nil {
		return true, err
	}
	info := cmd.Output()
	if info.Result == nil {
		return true, nil
	}
	b, err := channel.MarshalJSON(info.Of(out))
	if err != nil {
		return true, err
	}
	if text := jsontext.Value(b); text.Indent() == nil {
		b = text
	}
	_, err = fmt.Fprintln(c.out, string(b))
	return true, err
}

func (cmd *command) invalid(format string, a ...any) error {
	msg := fmt.Sprintf(format, a...) + "\nusage: " + cmd.usage()
	return gowuwu.ChannelError(channel.Key{}, gowuwu.CategoryInvalid, "invalid_args", msg)
}

// parse splits args into flags and plain values, then maps them to input fields.
func (cmd *command) parse(args []string) (normal map[string]channel.Raw, outside map[string][]string, err error) {
	values := map[string][]string{} // by flag
	var plain []string
	for len(args) > 0 {
		arg := args[0]
		args = args[1:]
		if arg == "--" {
			plain = append(plain, args...)
			break
		}
		name, isFlag := strings.CutPrefix(arg, "--")
		if !isFlag {
			plain = append(plain, arg)
			continue
		}
		name, value, has := strings.Cut(name, "=")
		f := cmd.lookup(name)
		switch {
		case f == nil:
			return nil, nil, cmd.invalid("unknown flag --%s", name)
		case has:
		case f.isBool:
			value = "true"
		case len(args) == 0:
			return nil, nil, cmd.invalid("--%s needs a value", name)
		default:
			value, args = args[0], args[1:]
		}
		if _, dup := values[name]; dup && (!f.isSlice || !f.Textual()) {
			return nil, nil, cmd.invalid("--%s specified more than once", name)
		}
		values[name] = append(values[name], value)
	}
	normal, outside = map[string]channel.Raw{}, map[string][]string{}
	for _, f := range cmd.flags {
		v := values[f.name]
		if v == nil && !f.outside && len(plain) > 0 {
			v, plain = plain[:1:1], plain[1:]
		}
		switch {
		case v == nil:
		case f.outside:
			outside[f.name] = v
		case f.Textual():
			normal[f.Name] = channel.Raw{Text: v}
		default:
			normal[f.Name] = channel.Raw{JSON: []byte(v[0])}
		}
	}
	if len(plain) > 0 {
		return nil, nil, cmd.invalid("unexpected argument %q", plain[0])
	}
	return normal, outside, nil
}
