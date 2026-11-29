// Package cli connects commands to the command line: todos.update becomes
// "todos update --id 1 --title Milk". Values without a flag fill the remaining fields in
// order, so "todos update 1 Milk" is the same. It uses only gowuwu's public API.
package cli

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"

	"github.com/gowuwu/gowuwu"
)

// Out is where output goes.
var Out io.Writer = os.Stdout

// CommandLine adds .CLI. It exposes nothing by itself.
type CommandLine[S any] struct{ gowuwu.Ext[S] }

// CLI puts this command on the command line.
func (c *CommandLine[S]) CLI() *S { return c.SetCommand(shown{}) }

type shown struct{}

func (*CommandLine[S]) Extend(app *gowuwu.Group) { app.Each(expose).Main(run) }

func expose(cmd *gowuwu.Command) error {
	if _, ok := cmd.Find[shown](); !ok {
		return nil
	}
	if cmd.Name == "help" {
		return errors.New("cli: the name \"help\" is taken: add .Name(\"...\")")
	}
	cmd.Expose("cli", cmd.Name)
	return nil
}

func run(ctx context.Context, all []*gowuwu.Command, args []string) (bool, error) {
	byName := map[string]*gowuwu.Command{}
	var cmds []*gowuwu.Command
	for _, cmd := range all {
		if _, ok := cmd.Exposed("cli"); !ok {
			continue
		}
		byName[cmd.Name] = cmd
		cmds = append(cmds, cmd)
	}
	if cmds == nil {
		return false, nil
	}
	meta := map[string]string{}
	for len(args) > 1 && args[0] == "--meta" {
		key, value, _ := strings.Cut(args[1], "=")
		meta[strings.ToLower(key)] = value
		args = args[2:]
	}
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		help(cmds)
		return true, nil
	}
	for n := len(args); n > 0; n-- {
		if cmd := byName[strings.Join(args[:n], ".")]; cmd != nil {
			return true, call(ctx, cmd, meta, args[n:])
		}
	}
	return false, nil // another extension may know it
}

func usage(cmd *gowuwu.Command) string {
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

func help(cmds []*gowuwu.Command) {
	fmt.Fprintln(Out, "Commands:")
	for _, cmd := range cmds {
		fmt.Fprintf(Out, "  %-45s %s\n", usage(cmd), cmd.Doc)
	}
}

func call(ctx context.Context, cmd *gowuwu.Command, meta map[string]string, args []string) error {
	values, err := parse(cmd, args)
	if err != nil {
		return fmt.Errorf("%w\nusage: %s", err, usage(cmd))
	}
	return cmd.Run(ctx, gowuwu.Request{
		Channel: "cli",
		Meta:    func(key string) string { return meta[strings.ToLower(key)] },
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

func parse(cmd *gowuwu.Command, args []string) (map[string][]string, error) {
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
