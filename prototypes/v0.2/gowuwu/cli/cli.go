// Package cli connects commands to the command line: todo.update becomes
// "todo update --id 1 --title Milk". Values without a flag fill the remaining fields in
// order, so "todo update 1 Milk" is the same.
package cli

import (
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

// Out is where output goes.
var Out io.Writer = os.Stdout

// In is where questions are answered.
var In io.Reader = os.Stdin

var errCanceled = &gowuwu.Error{Code: "canceled", Message: "canceled"}

// Args is what an input's CLI method receives.
type Args struct{ question string }

// Confirm asks before the command runs, once the input is valid. --yes skips it.
func (a *Args) Confirm(format string, args ...any) { a.question = fmt.Sprintf(format, args...) }

// CommandLine adds .CLI. It exposes nothing by itself.
type CommandLine[S any] struct{ gowuwu.Ext[S] }

// CLI puts this command on the command line.
func (c *CommandLine[S]) CLI() *S { return c.Connect(channel.CLI, connected{}) }

type connected struct{}

func (*CommandLine[S]) Setup(app *gowuwu.App) {
	var cmds []*gowuwu.Command
	app.Plan(channel.CLI, func(cmd *gowuwu.Command) error {
		cmds = append(cmds, cmd)
		seen := map[string]bool{"yes": true, "help": true}
		for _, name := range flags(cmd) {
			name = strings.ToLower(name)
			if seen[name] {
				return fmt.Errorf("the flag --%s would have two meanings: rename the field or add cli:\"flag=name\"", name)
			}
			seen[name] = true
		}
		return nil
	})
	app.Help(channel.CLI, func(args []string) bool { return help(cmds, args) })
	app.Main(func(ctx context.Context, args []string) (bool, error) {
		return run(ctx, cmds, args)
	})
}

// flagOf is the name of a field's flag.
func flagOf(f gowuwu.Field) string {
	if _, name, ok := channel.Tag(f.Tag, "cli"); ok {
		return name
	}
	return f.Name
}

// flags lists the flags of the fields, then the ones that rules read.
func flags(cmd *gowuwu.Command) (names []string) {
	for _, f := range cmd.Fields {
		names = append(names, flagOf(f))
	}
	for _, o := range cmd.Outside {
		if o.Channel == gowuwu.CLI {
			names = append(names, o.Name)
		}
	}
	return names
}

func run(ctx context.Context, cmds []*gowuwu.Command, args []string) (bool, error) {
	if cmds == nil {
		return false, nil
	}
	if len(args) == 0 {
		list(cmds)
		return true, nil
	}
	if cmd, rest := find(cmds, args); cmd != nil {
		return true, call(ctx, cmd, rest)
	}
	return false, nil // another extension may know it
}

// find splits "todo create Milk" into the command todo.create and its arguments.
func find(cmds []*gowuwu.Command, args []string) (cmd *gowuwu.Command, rest []string) {
	for n := len(args); n > 0; n-- {
		name := strings.Join(args[:n], ".")
		if i := slices.IndexFunc(cmds, func(c *gowuwu.Command) bool { return c.Name == name }); i >= 0 {
			return cmds[i], args[n:]
		}
	}
	return nil, args
}

func usage(cmd *gowuwu.Command) string {
	s := strings.ReplaceAll(cmd.Name, ".", " ")
	for i, name := range flags(cmd) {
		if i < len(cmd.Fields) && cmd.Fields[i].Required {
			s += " --" + name + " ..."
		} else {
			s += " [--" + name + "]"
		}
	}
	return s
}

// help answers --help and -h, for the whole app, for "todo" or for "todo create". As with
// --yes, they can be anywhere: a value that looks the same needs --title=--help. It returns
// false for what it doesn't know, which can belong to another extension.
func help(cmds []*gowuwu.Command, args []string) bool {
	at := slices.IndexFunc(args, func(a string) bool { return a == "--help" || a == "-h" })
	switch {
	case len(args) > 0 && args[0] == "help":
	case at < 0:
		return false
	case at > 0:
		if cmd, _ := find(cmds, args[:at]); cmd != nil {
			cmds = []*gowuwu.Command{cmd}
			break
		}
		group := strings.Join(args[:at], ".") + "."
		cmds = slices.DeleteFunc(slices.Clone(cmds), func(c *gowuwu.Command) bool { return !strings.HasPrefix(c.Name, group) })
	}
	if len(cmds) == 0 {
		return false
	}
	list(cmds)
	return true
}

func list(cmds []*gowuwu.Command) {
	fmt.Fprintln(Out, "Commands:")
	for _, cmd := range cmds {
		fmt.Fprintf(Out, "  %-45s %s\n", usage(cmd), cmd.Doc)
	}
}

func call(ctx context.Context, cmd *gowuwu.Command, args []string) error {
	yes := slices.Contains(args, "--yes")
	args = slices.DeleteFunc(args, func(a string) bool { return a == "--yes" })
	a := &Args{}
	outside := map[string]string{}
	args, err := readOutside(cmd, args, outside)
	if err != nil {
		return err
	}
	values, err := parse(cmd, args)
	if err != nil {
		return fmt.Errorf("%w\nusage: %s", err, usage(cmd))
	}
	text := map[string]bool{}
	for _, f := range cmd.Fields {
		text[f.Name] = f.Textual()
	}
	return cmd.Run(ctx, channel.CLI, channel.Request{
		Prepare: func(in any) error {
			if x, ok := in.(interface{ CLI(*Args) error }); ok {
				return x.CLI(a)
			}
			return nil
		},
		Confirm: func() error {
			if a.question == "" || yes {
				return nil
			}
			fmt.Fprint(Out, a.question+" [y/N] ")
			var answer string
			if fmt.Fscanln(In, &answer); answer != "y" {
				return errCanceled
			}
			return nil
		},
		Outside: func(_, name string) string { return outside[name] },
		Read: func(field string) (channel.Raw, bool, error) {
			v, ok := values[field]
			if ok && !text[field] {
				return channel.Raw{JSON: []byte(v[0])}, true, nil
			}
			return channel.Raw{Text: v}, ok, nil
		},
	}, func(out any) error {
		if out == nil {
			return nil
		}
		return write(out, !cmd.Stream)
	})
}

// readOutside takes the flags that rules read, such as --authorization.
func readOutside(cmd *gowuwu.Command, args []string, into map[string]string) (rest []string, err error) {
next:
	for len(args) > 0 {
		arg := args[0]
		args = args[1:]
		name, value, has := strings.Cut(strings.TrimPrefix(arg, "--"), "=")
		for _, o := range cmd.Outside {
			if o.Channel != gowuwu.CLI || !strings.HasPrefix(arg, "--") || name != o.Name {
				continue
			}
			if !has {
				if len(args) == 0 {
					return nil, fmt.Errorf("--%s needs a value", name)
				}
				value, args = args[0], args[1:]
			}
			into[name] = value
			continue next
		}
		rest = append(rest, arg)
	}
	return rest, nil
}

func write(v any, indent bool) error {
	b, err := gowuwu.JSON(v)
	if err != nil {
		return err
	}
	if text := jsontext.Value(b); indent && text.Indent() == nil {
		b = text
	}
	_, err = fmt.Fprintln(Out, string(b))
	return err
}

func parse(cmd *gowuwu.Command, args []string) (map[string][]string, error) {
	values := map[string][]string{}
	byFlag := map[string]gowuwu.Field{}
	var plain []string
	for _, f := range cmd.Fields {
		byFlag[flagOf(f)] = f
	}
	for len(args) > 0 {
		arg := args[0]
		args = args[1:]
		name, isFlag := strings.CutPrefix(arg, "--")
		if !isFlag {
			plain = append(plain, arg)
			continue
		}
		name, value, has := strings.Cut(name, "=")
		f, ok := byFlag[name]
		t := f.Type
		if t != nil && t.Kind() == reflect.Pointer {
			t = t.Elem()
		}
		switch {
		case !ok:
			return nil, fmt.Errorf("unknown flag --%s", name)
		case has:
		case t.Kind() == reflect.Bool:
			value = "true"
		case len(args) == 0:
			return nil, fmt.Errorf("--%s needs a value", name)
		default:
			value, args = args[0], args[1:]
		}
		values[f.Name] = append(values[f.Name], value)
	}
	for _, f := range cmd.Fields {
		if values[f.Name] == nil && len(plain) > 0 {
			values[f.Name], plain = plain[:1:1], plain[1:]
		}
	}
	if len(plain) > 0 {
		return nil, fmt.Errorf("unexpected argument %q", plain[0])
	}
	return values, nil
}
