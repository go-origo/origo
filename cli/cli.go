// Package cli is the command line channel. CLI("todo create") is "todo create --title Milk".
// Values without a flag fill the remaining fields in order: "todo create Milk" is the same.
// After "--", every argument is a value, even if it starts with "--".
package cli

import (
	"bufio"
	"cmp"
	"context"
	"encoding"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/origo-go/origo/core"
	"github.com/origo-go/origo/internal/channel"
	"github.com/origo-go/origo/internal/term"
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

// ConfirmKey identifies the chain metadata key used with Set to require CLI confirmation.
type ConfirmKey struct{}

// Confirm attaches an interactive confirmation prompt to a CLI command via Set(cli.Confirm, "prompt").
var Confirm = ConfirmKey{}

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

// CommandLine is the channel. Pass it to core.New.
type CommandLine struct {
	in      io.Reader
	out     io.Writer
	errOut  io.Writer
	yes     bool
	noColor bool
	name    string
	theme   resolvedTheme
	hasMCP  bool
	cmds    []*command
}

// New creates the command line channel.
func New(cfg Config) *CommandLine {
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
	t := f.Type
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
		if words[0] == "help" {
			errs = append(errs, fmt.Errorf("%s: %q is reserved", info.At, "help"))
			continue
		}
		if words[0] == "mcp" && hasMCP {
			errs = append(errs, fmt.Errorf("%s: %q is reserved when the MCP channel is attached", info.At, "mcp"))
			continue
		}
		own := map[string]int{}
		collectOwnFields(info.In, own)
		var staticPrompt string
		if rawPrompt, hasConfirm := info.Value(Confirm); hasConfirm {
			var isStr bool
			staticPrompt, isStr = rawPrompt.(string)
			if !isStr {
				errs = append(errs, fmt.Errorf("%s: cli.Confirm requires a string prompt, got %T", info.At, rawPrompt))
				continue
			}
		}
		hasDynamicConfirmer := info.In != nil && (info.In.Implements(cliConfirmerT) || reflect.PointerTo(info.In).Implements(cliConfirmerT))
		cmd := &command{
			Info:          info,
			words:         words,
			needsConfirm:  staticPrompt != "" || hasDynamicConfirmer,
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
	out := formatHelp(c.name, prefix, show, includeMCP, single, c.useColor(c.out), c.theme)
	_, _ = io.WriteString(c.out, out) // Help can only say true or false: a broken pipe is not a reason to run the command
	return true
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

func parseFlagToken(arg string) (name, value string, hasValue, isFlag bool) {
	if after, ok := strings.CutPrefix(arg, "--"); ok {
		if after == "" {
			return "", "", false, false
		}
		name, value, hasValue = strings.Cut(after, "=")
		return name, value, hasValue, true
	}
	if after, ok := strings.CutPrefix(arg, "-"); ok && after != "" {
		// Negative numbers and durations ("-5", "-.5", "-1h") stay values; "-x..." is a flag,
		// so a typo like "-titel" fails as an unknown flag instead of becoming a value.
		if after[0] >= '0' && after[0] <= '9' || after[0] == '.' {
			return "", "", false, false
		}
		name, value, hasValue = strings.Cut(after, "=")
		return name, value, hasValue, true
	}
	return "", "", false, false
}

func (c *CommandLine) withPrefix(prefix []string) []*command {
	return slices.DeleteFunc(slices.Clone(c.cmds), func(x *command) bool {
		return len(x.words) < len(prefix) || !slices.Equal(x.words[:len(prefix)], prefix)
	})
}

func (cmd *command) helpAt(args []string) int {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--":
			return -1
		case isHelp(arg):
			return i
		}
		name, _, has, isFlag := parseFlagToken(arg)
		if !isFlag || has {
			continue
		}
		if f := cmd.lookup(name); f != nil && !f.isBool {
			i++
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

// nearestFlag returns the flag a typo most likely meant, or "".
func (cmd *command) nearestFlag(name string) string {
	name = strings.ToLower(name)
	best, bestDist := "", -1
	for _, f := range cmd.flags {
		d := editDistance(name, strings.ToLower(f.name))
		if withinEditBudget(name, f.name, d) && (bestDist < 0 || d < bestDist) {
			best, bestDist = f.name, d
		}
	}
	return best
}

func (cmd *command) usage() string {
	words, parts := cmd.helpParts(false)
	return formatUsageLine(words, parts, false, resolvedTheme{})
}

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
	if c.hasMCP && len(args) > 0 && args[0] == "mcp" {
		return false, nil
	}
	cmd, rest := c.find(args)
	if cmd == nil {
		// Error messages stay plain text: whoever prints them decides on color.
		msg := "unknown command: " + term.Sanitize(strings.Join(args, " "))
		if show := c.withPrefix(args); len(show) > 0 {
			msg += "\n" + strings.TrimSuffix(formatHelp(c.name, args, show, false, false, false, c.theme), "\n")
		} else if sugs := c.suggest(args); len(sugs) > 0 {
			msg = formatSuggestionsError(args, sugs, false, c.theme)
		}
		// Answered here rather than by core's fallback, which would echo the raw arguments.
		return true, core.ChannelError(channel.Key{}, core.CategoryInvalid, "unknown_command", msg)
	}
	normal, outside, yesVal, yesProvided, err := cmd.parse(rest)
	if err != nil {
		return true, err
	}
	req := channel.Request{
		Outside: func(_, name string) ([]string, bool) {
			v, ok := outside[name]
			return v, ok
		},
		Read: func(field string) (channel.Raw, bool, error) {
			v, ok := normal[field]
			return v, ok, nil
		},
	}
	if cmd.needsConfirm {
		skipConfirm := c.yes
		if yesProvided {
			skipConfirm = yesVal // an explicit --yes=false overrides Config.Yes
		}
		req.Confirm = func(prompt string) error {
			if prompt == "" {
				prompt = cmd.confirmPrompt
			}
			if prompt == "" || skipConfirm {
				return nil
			}
			return c.askConfirm(ctx, prompt)
		}
	}
	out, err := cmd.Run(channel.Key{}, ctx, "cli", req)
	if err != nil {
		return true, err
	}
	return true, c.writeOutput(cmd, out)
}

func (c *CommandLine) askConfirm(ctx context.Context, prompt string) error {
	// A canceled context aborts like a declined prompt; a raw ctx.Err() would surface as an internal error.
	aborted := core.ChannelError(channel.Key{}, core.CategoryInvalid, "aborted", "command aborted")
	if ctx.Err() != nil {
		return aborted
	}
	prompt = strings.TrimSpace(term.Sanitize(prompt))
	color := c.useColor(c.errOut)
	msg := prompt + " [y/N]: "
	if color {
		msg = term.Paint(true, term.Bold+c.theme.required, "? ") +
			term.Paint(true, term.Bold, prompt) +
			term.Paint(true, c.theme.muted, " [y/N]: ")
	}
	if _, err := io.WriteString(c.errOut, msg); err != nil {
		return err
	}
	type readResult struct {
		line string
		err  error
	}
	read := make(chan readResult, 1)
	// An io.Reader read cannot be interrupted, so on cancel this goroutine
	// stays blocked until stdin yields; acceptable since the process is shutting down.
	go func() {
		line, err := bufio.NewReader(io.LimitReader(c.in, maxConfirmInput)).ReadString('\n')
		read <- readResult{line, err}
	}()
	var line string
	var err error
	select {
	case <-ctx.Done():
		return aborted
	case a := <-read:
		line, err = a.line, a.err
	}
	if err != nil && (!errors.Is(err, io.EOF) || line == "") {
		return aborted
	}
	answer := strings.TrimSpace(line)
	if strings.EqualFold(answer, "y") || strings.EqualFold(answer, "yes") {
		return nil
	}
	return aborted
}

func (c *CommandLine) writeOutput(cmd *command, out any) error {
	info := cmd.Output()
	if info.Result == nil {
		if fmtter, ok := asCLIFormatter(out); ok {
			return fmtter.CLIFormat(c.out)
		}
		return nil
	}
	val := info.Of(out)
	if fmtter, ok := asCLIFormatter(val); ok {
		return fmtter.CLIFormat(c.out)
	}
	if cmd.Out != info.Result {
		if fmtter, ok := asCLIFormatter(out); ok {
			return fmtter.CLIFormat(c.out)
		}
	}
	b, err := channel.MarshalJSON(val)
	if err != nil {
		return err
	}
	if text := jsontext.Value(b); text.Indent() == nil {
		b = text
	}
	_, err = fmt.Fprintln(c.out, string(b))
	return err
}

func asCLIFormatter(v any) (cliFormatter, bool) {
	if v == nil {
		return nil, false
	}
	rv := reflect.ValueOf(v)
	if rv.Kind() == reflect.Pointer && rv.IsNil() {
		return nil, false
	}
	if fmtter, ok := v.(cliFormatter); ok {
		return fmtter, true
	}
	if rv.Kind() != reflect.Pointer && reflect.PointerTo(rv.Type()).Implements(cliFormatterT) {
		ptr := reflect.New(rv.Type())
		ptr.Elem().Set(rv)
		return ptr.Interface().(cliFormatter), true
	}
	return nil, false
}

func (cmd *command) invalid(format string, a ...any) error {
	msg := fmt.Sprintf(format, a...) + "\nusage: " + cmd.usage()
	return core.ChannelError(channel.Key{}, core.CategoryInvalid, "invalid_args", msg)
}

func (cmd *command) parse(args []string) (normal map[string]channel.Raw, outside map[string][]string, yesVal, yesProvided bool, err error) {
	values := map[string][]string{}
	var plain []string
	for len(args) > 0 {
		arg := args[0]
		args = args[1:]
		if arg == "--" {
			plain = append(plain, args...)
			break
		}
		name, value, has, isFlag := parseFlagToken(arg)
		if !isFlag {
			plain = append(plain, arg)
			continue
		}
		f := cmd.lookup(name)
		switch {
		case f == nil:
			msg := "unknown flag --" + term.Sanitize(name)
			if near := cmd.nearestFlag(name); near != "" {
				msg += " (did you mean --" + near + "?)"
			}
			return nil, nil, false, false, cmd.invalid("%s", msg)
		case has:
		case f.isBool:
			value = "true"
		case len(args) == 0:
			return nil, nil, false, false, cmd.invalid("--%s needs a value", name)
		default:
			value, args = args[0], args[1:]
		}
		if _, dup := values[name]; dup && (!f.isSlice || !f.Textual()) {
			return nil, nil, false, false, cmd.invalid("--%s specified more than once", name)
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
		case cmd.needsConfirm && f.name == "yes":
			var parseErr error
			yesVal, parseErr = strconv.ParseBool(v[0])
			if parseErr != nil {
				return nil, nil, false, false, cmd.invalid("--yes must be true or false")
			}
			yesProvided = true
		case f.outside:
			outside[f.name] = v
		case f.Textual():
			normal[f.Name] = channel.Raw{Text: v}
		default:
			normal[f.Name] = channel.Raw{JSON: []byte(v[0])}
		}
	}
	if len(plain) > 0 {
		return nil, nil, false, false, cmd.invalid("unexpected argument %q", plain[0])
	}
	return normal, outside, yesVal, yesProvided, nil
}
