// Package direct is an experiment: Go calls as an ordinary channel, with only gowuwu's public
// API. It works, but compare it with app.Call in direct_test.go.
package direct

import (
	"context"
	"fmt"

	"github.com/gowuwu/gowuwu"
)

type Calls[S any] struct{ gowuwu.Ext[S] }

// Direct lets Go code call this command.
func (d *Calls[S]) Direct() *S { return d.SetCommand(on{}) }

type on struct{}

func (*Calls[S]) Extend(app *gowuwu.Group) {
	app.Each(func(cmd *gowuwu.Command) error {
		if _, ok := cmd.Find[on](); ok {
			cmd.Expose("direct", cmd.Name)
		}
		return nil
	})
}

// Do calls a command by name. Go can't check the name, I or O.
func Do[O, I any](ctx context.Context, cmds []*gowuwu.Command, name string, in I) (out O, err error) {
	for _, cmd := range cmds {
		if a, ok := cmd.Exposed("direct"); !ok || a != name {
			continue
		}
		data, err := gowuwu.JSON(in) // Read accepts only text or JSON
		if err != nil {
			return out, err
		}
		read := gowuwu.ReadJSON(data, cmd.Fields)
		err = cmd.Run(ctx, gowuwu.Request{Channel: "direct", Read: read}, func(v any) error {
			o, ok := v.(O)
			if !ok {
				return fmt.Errorf("direct: %s returns %T, not %T", name, v, out)
			}
			out = o
			return nil
		})
		return out, err
	}
	return out, fmt.Errorf("direct: no command is called %q", name)
}
