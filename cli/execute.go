package cli

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/term"
)

// Main runs a command. It returns false for what it doesn't know.
func (c *CommandLine) Main(_ channel.Key, ctx context.Context, args []string) (bool, error) {
	if c.hasMCP && len(args) > 0 && args[0] == "mcp" {
		return false, nil
	}
	if len(args) > 0 && args[0] == commandsName {
		return true, c.listCommands(args[1:])
	}
	cmd, rest := c.find(args)
	if cmd == nil {
		// Error messages stay plain text: whoever prints them decides on color.
		msg := "unknown command: " + term.Sanitize(strings.Join(args, " "))
		if show := c.withPrefix(args); len(show) > 0 {
			msg += "\n" + strings.TrimSuffix(formatHelp(c.name, args, show, builtins{}, false, false, c.theme), "\n")
		} else if sugs := c.suggest(args); len(sugs) > 0 {
			msg = formatSuggestionsError(args, sugs)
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
	if cmd.Stream {
		return true, cmd.RunStream(channel.Key{}, ctx, "cli", req, func(item any) error {
			return c.writeItem(ctx, cmd, item)
		})
	}
	out, err := cmd.Run(channel.Key{}, ctx, "cli", req)
	if err != nil {
		return true, err
	}
	return true, c.writeOutput(ctx, cmd, out)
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

func (c *CommandLine) writeOutput(ctx context.Context, cmd *command, out any) error {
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
		cmd.ReportFailure(channel.Key{}, ctx, "cli", "the output can't be JSON", err)
		return err
	}
	if text := jsontext.Value(b); text.Indent() == nil {
		b = text
	}
	_, err = fmt.Fprintln(c.out, string(b))
	return err
}

// writeItem prints one stream item as a compact NDJSON line. CLIFormat is not used:
// a line per item keeps the output parseable while the stream runs.
func (c *CommandLine) writeItem(ctx context.Context, cmd *command, item any) error {
	b, err := channel.MarshalJSON(item)
	if err != nil {
		cmd.ReportFailure(channel.Key{}, ctx, "cli", "a stream item can't be JSON", err)
		return core.Internal
	}
	_, err = c.out.Write(append(b, '\n'))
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
