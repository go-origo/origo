package topic

import (
	"context"

	"github.com/gowuwu/gowuwu"
)

type Config struct {
	Subscribe func(ctx context.Context, topic string, handle func(data []byte) error)
}

type Topics[S any] struct{ gowuwu.Ext[S] }

func (t *Topics[S]) Topic(name string) *S { return t.Link("topic", name) }

func (*Topics[S]) Setup(a *gowuwu.App) {
	cfg := a.Config[Config]()
	a.Start(func(ctx context.Context) error {
		for _, l := range a.Links("topic") {
			cfg.Subscribe(ctx, l.Address, func(data []byte) error {
				return l.Run(ctx, l.JSON(data), nil)
			})
		}
		<-ctx.Done()
		return nil
	})
}
