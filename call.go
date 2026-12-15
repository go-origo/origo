package origo

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"

	"encoding/json/jsontext"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/manifest"
)

// callStdin is what "command:call --json -" reads.
var callStdin io.Reader = os.Stdin

func commandCall[S any, P interface {
	*S
	Build() error
}](o Options[S], args []string, w io.Writer) error {
	fs := flags("command:call")
	input := fs.String("json", "", "the input as a JSON object, @file to read it from a file, or - from stdin (default {})")
	pretty := fs.Bool("pretty", false, "indent the JSON result")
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
		if info.Stream {
			item = write
		}
		out, err := info.CallJSON(channel.Key{}, ctx, data, item)
		if err != nil || info.Stream {
			return err
		}
		return write(out)
	})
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
