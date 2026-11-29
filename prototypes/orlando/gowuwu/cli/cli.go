// Package cli connects commands to the command line: todos.update becomes
// "todos update --id 1 --title Milk". Values without a flag fill the remaining fields in
// order, so "todos update 1 Milk" is the same. It uses only gowuwu's public API.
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
func (c *CommandLine[S]) CLI() *S { return c.Link("cli", "") }

func (*CommandLine[S]) Setup(app *gowuwu.App) {
	app.Main(func(ctx context.Context, args []string) (bool, error) {
		return run(ctx, app.Links("cli"), args)
	})
}

func run(ctx context.Context, links []*gowuwu.Link, args []string) (bool, error) {
	if links == nil {
		return false, nil
	}
	byName := map[string]*gowuwu.Link{}
	for _, l := range links {
		byName[l.Address] = l
	}
	meta := map[string]string{}
	for len(args) > 1 && args[0] == "--meta" {
		key, value, _ := strings.Cut(args[1], "=")
		meta[strings.ToLower(key)] = value
		args = args[2:]
	}
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		help(links)
		return true, nil
	}
	for n := len(args); n > 0; n-- {
		if l := byName[strings.Join(args[:n], ".")]; l != nil {
			return true, call(ctx, l, meta, args[n:])
		}
	}
	return false, nil // another extension may know it
}

func usage(cmd *gowuwu.Link) string {
	s := strings.ReplaceAll(cmd.Name, ".", " ")
	for _, f := range cmd.Fields {
		if f.Required {
			s += " --" + f.Name + " ..."
		} else {
			s += " [--" + f.Name + "]"
		}
	}
	return s
}

func help(cmds []*gowuwu.Link) {
	fmt.Fprintln(Out, "Commands:")
	for _, cmd := range cmds {
		fmt.Fprintf(Out, "  %-45s %s\n", usage(cmd), cmd.Doc)
	}
}

func call(ctx context.Context, cmd *gowuwu.Link, meta map[string]string, args []string) error {
	yes := slices.Contains(args, "--yes")
	args = slices.DeleteFunc(args, func(a string) bool { return a == "--yes" })
	a := &Args{}
	values, err := parse(cmd, args)
	if err != nil {
		return fmt.Errorf("%w\nusage: %s", err, usage(cmd))
	}
	return cmd.Run(ctx, gowuwu.Request{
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
		Meta: func(key string) string { return meta[strings.ToLower(key)] },
		Read: func(f gowuwu.Field) (gowuwu.Raw, bool, error) {
			v, ok := values[f.Name]
			if ok && !f.Textual() {
				return gowuwu.Raw{JSON: []byte(v[0])}, true, nil
			}
			return gowuwu.Raw{Text: v}, ok, nil
		},
	}, func(out any) error {
		if out == nil {
			return nil
		}
		return write(out, !cmd.Stream)
	})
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

func parse(cmd *gowuwu.Link, args []string) (map[string][]string, error) {
	values := map[string][]string{}
	flags := map[string]gowuwu.Field{}
	var plain []string
	for _, f := range cmd.Fields {
		flags[f.Name] = f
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
		f, ok := flags[name]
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
		values[name] = append(values[name], value)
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
