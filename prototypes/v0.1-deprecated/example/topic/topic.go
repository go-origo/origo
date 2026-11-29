package topic

import (
	"context"

	"github.com/gowuwu/gowuwu"
)

type Broker interface {
	Subscribe(ctx context.Context, topic string, handle func(data []byte) error)
}

type Config struct{ Broker Broker }

type Topics[S any] struct{ gowuwu.Ext[S] }

func (t *Topics[S]) Topic(name string) *S { return t.SetCommand(topic(name)) }

type topic string

func (*Topics[S]) Extend(app *gowuwu.Group) {
	cfg, _ := app.Config[Config]()
	if cfg.Broker == nil {
		app.Fail("needs topic.Config{Broker: ...}")
		return
	}
	app.Each(func(cmd *gowuwu.Command) error {
		if name, ok := cmd.Find[topic](); ok {
			cmd.Expose("topic", string(name))
		}
		return nil
	})
	app.Start(func(ctx context.Context, cmds []*gowuwu.Command) error {
		for _, cmd := range cmds {
			if name, ok := cmd.Exposed("topic"); ok {
				cfg.Broker.Subscribe(ctx, name, func(data []byte) error {
					req := gowuwu.Request{Channel: "topic", Read: gowuwu.ReadJSON(data, cmd.Fields)}
					return cmd.Run(ctx, req, func(any) error { return nil })
				})
			}
		}
		<-ctx.Done()
		return nil
	})
}
