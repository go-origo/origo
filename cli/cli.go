// Package cli is the command line channel. CLI("todo create") is "todo create --title Milk".
// Values without a flag fill the remaining fields in order: "todo create Milk" is the same.
// After "--", every argument is a value, even if it starts with "--".
package cli

import (
	"cmp"
	"context"
	"encoding"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"slices"
	"strings"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/term"
)

// Config configures the command line channel.
type Config struct {
	In      io.Reader // default: os.Stdin
	Out     io.Writer // default: os.Stdout
	Err     io.Writer // default: os.Stderr
	Yes     bool      // skip interactive confirmation prompts
	NoColor bool      // disable ANSI styling even on interactive terminals
	Name    string    // title shown in the help overview (default: "origo CLI")
	// ColorScheme overrides the default help colors; return only the fields to change.
	ColorScheme func(LightDarkFunc) ColorScheme
}

type confirmKey struct{}

// Confirm asks the user to confirm before the command runs, unless they pass
// --yes or Config.Yes is set: CLI("delete-all", cli.Confirm("Delete all todos?")).
// An input with a CLIConfirm method asks with a prompt built from the input instead.
// Confirm("") turns off a prompt set on the branch.
func Confirm(prompt string) core.CLIOption {
	return core.NewCLIOption(channel.Key{}, confirmKey{}, prompt)
}

// NeedsConfirm reports whether the CLI asks to confirm before running the command,
// so it accepts --yes.
func NeedsConfirm(_ channel.Key, info *core.Info) bool {
	prompt, _ := channel.Setting[string](info, confirmKey{})
	return prompt != "" || info.In != nil && (info.In.Implements(cliConfirmerT) || reflect.PointerTo(info.In).Implements(cliConfirmerT))
}

// ConfirmPrompt is the prompt Confirm set on the command, or "".
func ConfirmPrompt(_ channel.Key, info *core.Info) string {
	prompt, _ := channel.Setting[string](info, confirmKey{})
	return prompt
}

type cliConfirmer interface {
	CLIConfirm(context.Context) string
}

type cliFormatter interface {
	CLIFormat(io.Writer) error
}

var (
	cliConfirmerT    = reflect.TypeFor[cliConfirmer]()
	cliFormatterT    = reflect.TypeFor[cliFormatter]()
	textUnmarshalerT = reflect.TypeFor[encoding.TextUnmarshaler]()
)

// maxConfirmInput caps how much stdin a confirmation prompt reads.
const maxConfirmInput = 1024

// CommandLine is the channel. List it in origo.Config.Channels.
type CommandLine struct {
	given   Config // what New received
	in      io.Reader
	out     io.Writer
	errOut  io.Writer
	yes     bool
	noColor bool
	name    string
	theme   resolvedTheme
	hasMCP  bool
	cmds    []*command
	listing commandListing
}

// New creates the command line channel.
func New(cfg Config) *CommandLine {
	given := cfg
	if cfg.In == nil {
		cfg.In = os.Stdin
	}
	if cfg.Out == nil {
		cfg.Out = os.Stdout
	}
	if cfg.Err == nil {
		cfg.Err = os.Stderr
	}
	return &CommandLine{
		given:   given,
		in:      cfg.In,
		out:     cfg.Out,
		errOut:  cfg.Err,
		yes:     cfg.Yes,
		noColor: cfg.NoColor,
		name:    cfg.Name,
		theme:   resolveTheme(cfg),
	}
}

func (c *CommandLine) useColor(w io.Writer) bool {
	return !c.noColor && term.ColorEnabled(w)
}

// Config returns the configuration New received, before its defaults. origo.New reads it to
// apply the environment and Options.Configure to a copy.
func (c *CommandLine) Config(channel.Key) Config { return c.given }

// Name returns "cli".
func (*CommandLine) Name() string { return "cli" }

type command struct {
	*core.Info
	words         []string
	flags         []flag
	needsConfirm  bool
	confirmPrompt string
}

type flag struct {
	core.Field
	name    string
	outside bool
	isBool  bool
	isSlice bool
}

func newFlag(f core.Field, name string, outside bool) flag {
	t := f.ValueType()
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return flag{
		Field:   f,
		name:    name,
		outside: outside,
		isBool:  t.Kind() == reflect.Bool,
		// A slice that parses itself from text is one value, not a repeatable flag.
		isSlice: t.Kind() == reflect.Slice && t.Elem().Kind() != reflect.Uint8 &&
			!t.Implements(textUnmarshalerT) && !reflect.PointerTo(t).Implements(textUnmarshalerT),
	}
}

// Attach plans every command. The core calls it once, at the end of Build.
func (c *CommandLine) Attach(_ channel.Key, b *core.Built) error {
	hasMCP := b.HasChannel(channel.Key{}, "mcp")
	var cmds []*command
	var errs []error
	for _, info := range b.Commands {
		view, ok := info.For("cli")
		words := strings.Fields(info.Address("cli"))
		if !ok || len(words) == 0 {
			continue
		}
		if words[0] == "help" || words[0] == commandsName {
			errs = append(errs, fmt.Errorf("%s: %q is reserved", info.At, words[0]))
			continue
		}
		if words[0] == "mcp" && hasMCP {
			errs = append(errs, fmt.Errorf("%s: %q is reserved when the MCP channel is attached", info.At, "mcp"))
			continue
		}
		own := map[string]int{}
		collectOwnFields(info.In, own)
		staticPrompt, _ := channel.Setting[string](info, confirmKey{})
		cmd := &command{
			Info:          info,
			words:         words,
			needsConfirm:  NeedsConfirm(channel.Key{}, info),
			confirmPrompt: staticPrompt,
		}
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
		if cmd.needsConfirm {
			cmd.flags = append(cmd.flags, flag{
				Field:   core.Field{Type: reflect.TypeFor[bool]()},
				name:    "yes",
				outside: true,
				isBool:  true,
			})
		}
		seen := map[string]bool{"help": true, "h": true}
		for _, f := range cmd.flags {
			key := strings.ToLower(f.name)
			if seen[key] {
				errs = append(errs, fmt.Errorf("%s: the flag --%s has two meanings, or is reserved: rename it", info.At, f.name))
			}
			seen[key] = true
		}
		cmds = append(cmds, cmd)
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	c.hasMCP = hasMCP
	c.cmds = cmds
	c.listing = newListing(b)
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

// Help answers "help", "--help", "-help" and "-h" for the app, for "todo" or for "todo create".
// It returns false when the arguments are not a help request, or name nothing known.
func (c *CommandLine) Help(_ channel.Key, args []string) bool {
	if isCommandsHelp(args) {
		_, _ = fmt.Fprintf(c.out, "%s  %s\n", commandsUsage, commandsSummary)
		return true
	}
	var (
		prefix     []string
		show       []*command
		includeMCP bool
		single     bool
	)
	switch {
	case len(args) > 0 && args[0] == "help":
		prefix = slices.DeleteFunc(slices.Clone(args[1:]), isHelp) // "help --help" is "help"
		switch {
		case len(prefix) == 0:
			show = slices.Clone(c.cmds)
			includeMCP = c.hasMCP
		case c.hasMCP && len(prefix) == 1 && prefix[0] == "mcp":
			includeMCP = true
			single = true
		default:
			show = c.withPrefix(prefix)
			if len(show) == 1 && slices.Equal(show[0].words, prefix) {
				single = true
			}
		}
	default:
		if c.hasMCP && len(args) >= 2 && args[0] == "mcp" && hasHelpArg(args[1:]) {
			prefix = []string{"mcp"}
			includeMCP = true
			single = true
			break
		}
		cmd, rest := c.find(args)
		if cmd != nil {
			if cmd.helpAt(rest) < 0 {
				return false
			}
			prefix = cmd.words
			show = []*command{cmd}
			single = true
			break
		}
		at := slices.IndexFunc(args, func(a string) bool { return a == "--" || isHelp(a) })
		if at < 0 || !isHelp(args[at]) {
			return false
		}
		prefix = args[:at]
		show = c.withPrefix(prefix)
		if len(prefix) == 0 {
			includeMCP = c.hasMCP
		}
	}
	if len(show) == 0 && !includeMCP {
		return false
	}
	out := formatHelp(c.name, prefix, show, builtins{mcp: includeMCP, commands: len(prefix) == 0}, single, c.useColor(c.out), c.theme)
	_, _ = io.WriteString(c.out, out) // Help can only say true or false: a broken pipe is not a reason to run the command
	return true
}

// isCommandsHelp matches "help commands" and "commands" followed by a help flag.
func isCommandsHelp(args []string) bool {
	if len(args) == 0 {
		return false
	}
	if args[0] == "help" {
		rest := slices.DeleteFunc(slices.Clone(args[1:]), isHelp)
		return len(rest) == 1 && rest[0] == commandsName
	}
	return args[0] == commandsName && hasHelpArg(args[1:])
}

func isHelp(a string) bool { return a == "--help" || a == "-h" || a == "-help" }

func hasHelpArg(args []string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		if isHelp(a) {
			return true
		}
	}
	return false
}
