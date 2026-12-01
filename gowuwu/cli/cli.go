// Package cli is the command line channel. CLI("todo create") is "todo create --title Milk".
// Values without a flag fill the remaining fields in order: "todo create Milk" is the same.
package cli

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"reflect"
	"slices"
	"strings"

	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/internal/channel"
)

type Config struct {
	Out io.Writer // default: os.Stdout
}

// CommandLine is the channel. Pass it to gowuwu.New.
type CommandLine struct {
	out  io.Writer
	cmds []*command
}

func New(cfg Config) *CommandLine {
	if cfg.Out == nil {
		cfg.Out = os.Stdout
	}
	return &CommandLine{out: cfg.Out}
}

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
}

// Attach plans every command. The core calls it once, at the end of Build.
func (c *CommandLine) Attach(_ channel.Key, b *gowuwu.Built) error {
	for _, info := range b.Commands {
		cmd := &command{Info: info, words: strings.Fields(info.Address("cli"))}
		if cmd.words[0] == "help" {
			return fmt.Errorf("%s: %q is reserved", info.At, "help")
		}
		view := info.For("cli")
		for _, f := range view.Fields {
			if f.Normal("cli") {
				cmd.flags = append(cmd.flags, flag{f, f.Name, false})
			}
		}
		for _, o := range view.Outside {
			if o.Channel == "cli" {
				cmd.flags = append(cmd.flags, flag{o.Field, o.Name, true})
			}
		}
		seen := map[string]bool{"help": true}
		for _, f := range cmd.flags {
			if seen[strings.ToLower(f.name)] {
				return fmt.Errorf("%s: the flag --%s has two meanings, or is reserved: rename it", info.At, f.name)
			}
			seen[strings.ToLower(f.name)] = true
		}
		c.cmds = append(c.cmds, cmd)
	}
	return nil
}

// Help answers --help, -h and help for the app, for "todo" or for "todo create".
func (c *CommandLine) Help(_ channel.Key, args []string) bool {
	at := slices.IndexFunc(args, func(a string) bool { return a == "--help" || a == "-h" })
	show := c.cmds
	switch {
	case len(args) > 0 && args[0] == "help":
	case at < 0:
		return false
	default:
		if cmd, _ := c.find(args[:at]); cmd != nil {
			show = []*command{cmd}
			break
		}
		show = slices.DeleteFunc(slices.Clone(c.cmds), func(x *command) bool {
			return len(x.words) < at || !slices.Equal(x.words[:at], args[:at])
		})
	}
	if len(show) == 0 {
		return false
	}
	fmt.Fprintln(c.out, "Commands:")
	for _, cmd := range show {
		fmt.Fprintf(c.out, "  %-50s %s\n", cmd.usage(), cmd.Doc.Summary)
	}
	return true
}

func (cmd *command) usage() string {
	s := strings.Join(cmd.words, " ")
	for _, f := range cmd.flags {
		if f.Required {
			s += " --" + f.name + " ..."
		} else {
			s += " [--" + f.name + "]"
		}
	}
	return s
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
		return true, fmt.Errorf("%w\nusage: %s", err, cmd.usage())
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
	b, err := json.Marshal(info.Of(out))
	if err != nil {
		return true, err
	}
	if text := jsontext.Value(b); text.Indent() == nil {
		b = text
	}
	_, err = fmt.Fprintln(c.out, string(b))
	return true, err
}

func (cmd *command) parse(args []string) (normal map[string]channel.Raw, outside map[string][]string, err error) {
	values := map[string][]string{} // by flag
	var plain []string
	for len(args) > 0 {
		arg := args[0]
		args = args[1:]
		name, isFlag := strings.CutPrefix(arg, "--")
		if !isFlag {
			plain = append(plain, arg)
			continue
		}
		name, value, has := strings.Cut(name, "=")
		i := slices.IndexFunc(cmd.flags, func(f flag) bool { return f.name == name })
		switch {
		case i < 0:
			return nil, nil, fmt.Errorf("unknown flag --%s", name)
		case has:
		case isBool(cmd.flags[i].Type):
			value = "true"
		case len(args) == 0:
			return nil, nil, fmt.Errorf("--%s needs a value", name)
		default:
			value, args = args[0], args[1:]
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
		return nil, nil, fmt.Errorf("unexpected argument %q", plain[0])
	}
	return normal, outside, nil
}

func isBool(t reflect.Type) bool {
	return t.Kind() == reflect.Bool || t.Kind() == reflect.Pointer && t.Elem().Kind() == reflect.Bool
}
