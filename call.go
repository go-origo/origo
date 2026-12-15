package origo

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"

	"encoding/json/jsontext"

	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/manifest"
	"github.com/go-origo/origo/internal/term"
)

// callStdin is what "command:call --json -" and a confirmation prompt read.
var callStdin io.Reader = os.Stdin

// callIsTerminal reports whether a confirmation prompt can ask on callStdin.
var callIsTerminal = func() bool {
	f, ok := callStdin.(*os.File)
	return ok && term.IsTTY(f)
}

func commandCall[S any, P interface {
	*S
	Build() error
}](o Options[S], args []string, w, errOut io.Writer) error {
	fs := flags("command:call")
	input := fs.String("json", "", "the input as a JSON object, @file to read it from a file, or - from stdin (default {})")
	pretty := fs.Bool("pretty", false, "indent the JSON result")
	yes := fs.Bool("yes", false, "confirm a command that asks to, as the CLI's --yes does")
	pos, err := parse(fs, args, w)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usage("takes one command, such as todos.Service.Create, \"POST /todos\" or \"todo create\"")
	}
	data, err := callInput(*input)
	if err != nil {
		return err
	}
	write := func(v any) error {
		b, err := marshalCall(v, *pretty)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(w, "%s\n", b)
		return err
	}
	return withApp[S, P](o, func(_ *S, built *core.Built, m *manifest.Manifest) error {
		c, err := findCommand(m, pos[0])
		if err != nil {
			return err
		}
		var info *core.Info
		for i, id := range manifest.IDs(built) {
			if id == c.ID {
				info = i
			}
		}
		if info == nil {
			return core.ChannelError(channel.Key{}, core.CategoryNotFound, "unknown_command", fmt.Sprintf("%s authorizes a subscription: it is not a command to call", manifest.ShortID(c)))
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		var item func(any) error
		// itemErr fails the call even when the command ignores Send's error.
		var itemErr error
		if info.Stream {
			item = func(v any) error {
				b, err := marshalCall(v, *pretty)
				if err != nil {
					// An *Error stops the stream as failed; any other error would
					// end it as if the reader had gone.
					_, _ = fmt.Fprintf(errOut, "error: a stream item can't be JSON: %s\n", term.Sanitize(err.Error()))
					itemErr = core.Internal
					return itemErr
				}
				_, err = fmt.Fprintf(w, "%s\n", b)
				return err
			}
		}
		var confirm func(string) error
		if cli.NeedsConfirm(channel.Key{}, info) {
			confirm = callConfirm(info, *yes, *input == "-", errOut)
		}
		out, err := info.CallJSON(channel.Key{}, ctx, data, item, confirm)
		if err != nil || info.Stream {
			return cmp.Or(err, itemErr)
		}
		// Headers, cookies and the status stay out, as on every channel.
		return write(info.Output().Of(out))
	})
}

// callConfirm asks as the CLI does before a command with cli.Confirm or a
// CLIConfirm input runs: --yes skips it, and without a terminal to ask on
// (or with the input on stdin) the command is refused.
func callConfirm(info *core.Info, yes, inputOnStdin bool, errOut io.Writer) func(string) error {
	aborted := core.ChannelError(channel.Key{}, core.CategoryInvalid, "aborted", "command aborted")
	return func(prompt string) error {
		if prompt == "" {
			prompt = cli.ConfirmPrompt(channel.Key{}, info)
		}
		if prompt == "" || yes {
			return nil
		}
		prompt = strings.TrimSpace(term.Sanitize(prompt))
		if inputOnStdin || !callIsTerminal() {
			return core.ChannelError(channel.Key{}, core.CategoryInvalid, "confirm_required", prompt+": pass --yes to confirm without a terminal")
		}
		_, _ = fmt.Fprintf(errOut, "%s [y/N]: ", prompt)
		line, err := bufio.NewReader(io.LimitReader(callStdin, 1024)).ReadString('\n')
		if err != nil && (!errors.Is(err, io.EOF) || line == "") {
			return aborted
		}
		if answer := strings.TrimSpace(line); strings.EqualFold(answer, "y") || strings.EqualFold(answer, "yes") {
			return nil
		}
		return aborted
	}
}

// callInput reads the --json value: the object itself, @file or - for stdin.
func callInput(v string) ([]byte, error) {
	switch {
	case v == "-":
		return io.ReadAll(callStdin)
	case strings.HasPrefix(v, "@"):
		return os.ReadFile(v[1:])
	default:
		return []byte(v), nil
	}
}

func marshalCall(v any, pretty bool) ([]byte, error) {
	if pretty {
		return channel.MarshalJSON(v, jsontext.WithIndent("  "))
	}
	return channel.MarshalJSON(v)
}

// findCommand returns the one command ref names, as route:show finds it.
func findCommand(m *manifest.Manifest, ref string) (*manifest.Command, error) {
	found := m.Find(ref)
	switch len(found) {
	case 0:
		return nil, core.ChannelError(channel.Key{}, core.CategoryNotFound, "unknown_command", fmt.Sprintf("no command matches %q: see route:list", ref))
	case 1:
		return found[0], nil
	default:
		ids := make([]string, len(found))
		for i, c := range found {
			ids[i] = manifest.ShortID(c)
		}
		return nil, core.ChannelError(channel.Key{}, core.CategoryInvalid, "ambiguous_command", fmt.Sprintf("%q matches %d commands: %s", ref, len(found), strings.Join(ids, ", ")))
	}
}
