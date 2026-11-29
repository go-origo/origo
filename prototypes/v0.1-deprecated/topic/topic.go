// Package topic connects commands to a message broker. It is written by a third party, and
// does everything that web does with the same public API.
package topic

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/gowuwu/gowuwu"
)

// ---- what the broker gives -------------------------------------------------

type Message struct {
	Topic, Key string
	Headers    map[string]string
	Data       []byte
}

// Handler runs one message. reply is called for every output. The broker sends the message
// again when ShouldRetry is true.
type Handler func(ctx context.Context, m Message, reply func([]byte) error) error

type Broker interface {
	Subscribe(ctx context.Context, topics []string, h Handler) error // until ctx ends
}

// Retry can be added to an error: gowuwu.Conflict("busy").With(topic.Retry(true)).
type Retry bool

func ShouldRetry(err error) bool {
	e, ok := errors.AsType[*gowuwu.Error](err)
	if !ok {
		return false
	}
	if r, ok := e.Find[Retry](); ok {
		return bool(r)
	}
	return e.Kind == gowuwu.KindUnavailable || e.Kind == gowuwu.KindTimeout
}

// ---- what users call -------------------------------------------------------

// Config is for gowuwu.NewApp. Run takes the messages from Broker.
type Config struct{ Broker Broker }

// Topics connects commands to topics. It exposes nothing by itself.
type Topics[S any] struct{ gowuwu.Ext[S] }

// Topic connects this command, as Get and Post do on HTTP.
func (t *Topics[S]) Topic(name string) *S { return t.SetCommand(route{name: name}) }

// TopicPrefix goes before every topic below, as Path does on HTTP.
func (t *Topics[S]) TopicPrefix(p string) *S { return t.Set(prefix(p)) }

// Intercept runs around every message below, as Middleware does on HTTP.
func (t *Topics[S]) Intercept(f func(Handler) Handler) *S { return t.Append(intercept(f)) }

// Subscribe adds a plain handler that every rule above protects, as Handle does on HTTP.
func (t *Topics[S]) Subscribe(name string, h Handler) *S {
	cmd := t.Endpoint("topic", func(ctx context.Context) error {
		d := ctx.Value(deliveryKey{}).(delivery)
		return h(ctx, d.m, d.reply)
	})
	return t.At(cmd.SetCommand(route{name, true}))
}

// Receiver builds the app and returns one Handler for the topics below this place, as
// Handler does on HTTP. It connects to nothing.
func (t *Topics[S]) Receiver() (Handler, error) {
	here := t.Here()
	if err := here.Build(); err != nil {
		return nil, err
	}
	return receiver(here.Commands()), nil
}

// TopicSpec describes the topics below this place, as Spec does on HTTP.
func (t *Topics[S]) TopicSpec() ([]byte, error) {
	here := t.Here()
	if err := here.Build(); err != nil {
		return nil, err
	}
	schemas, channels := gowuwu.NewSchemas("#/components/schemas/"), map[string]any{}
	for _, cmd := range here.Commands() {
		if name, ok := cmd.Exposed("topic"); ok {
			c := map[string]any{"title": cmd.Name, "description": cmd.Doc, "input": schemas.Object(cmd.Fields)}
			if cmd.Out != nil {
				c["output"] = schemas.Type(cmd.Out)
			}
			channels[name] = c
		}
	}
	return json.Marshal(map[string]any{"channels": channels, "schemas": schemas.Named()}, json.Deterministic(true))
}

type (
	route struct {
		name string
		raw  bool
	}
	prefix      string
	intercept   func(Handler) Handler
	deliveryKey struct{}
	delivery    struct {
		m     Message
		reply func([]byte) error
	}
)

// ---- how it connects -------------------------------------------------------

func (*Topics[S]) Extend(app *gowuwu.Group) {
	cfg, _ := app.Config[Config]()
	app.Each(connect)
	app.Ready(func(cmds []*gowuwu.Command) error {
		var topics []string
		for _, cmd := range cmds {
			if name, ok := cmd.Exposed("topic"); ok {
				topics = append(topics, name)
			}
		}
		if topics == nil {
			return nil
		}
		app.Start(func(ctx context.Context, cmds []*gowuwu.Command) error {
			if cfg.Broker == nil {
				return errors.New("topic: add topic.Config{Broker: ...} to gowuwu.NewApp")
			}
			return cfg.Broker.Subscribe(ctx, topics, receiver(cmds))
		})
		return nil
	})
}

func connect(cmd *gowuwu.Command) error {
	r, ok := cmd.Find[route]()
	if !ok {
		return nil
	}
	var name strings.Builder
	for _, p := range cmd.All[prefix]() {
		name.WriteString(string(p))
	}
	name.WriteString(r.name)
	cmd.Expose("topic", name.String())
	if r.raw {
		cmd.Name = "topic " + name.String()
	}
	keys := 0
	for _, f := range cmd.Fields {
		if _, ok := f.Tag.Lookup("key"); ok { // its own source tag, like path or header
			keys++
		}
	}
	if keys > 1 {
		return fmt.Errorf("topic: %v has %d key tags: keep one", cmd.In, keys)
	}
	return nil
}

func receiver(cmds []*gowuwu.Command) Handler {
	byTopic := map[string]Handler{}
	for _, cmd := range cmds {
		if name, ok := cmd.Exposed("topic"); ok {
			h := handler(cmd)
			for _, f := range slices.Backward(cmd.All[intercept]()) {
				h = f(h)
			}
			byTopic[name] = h
		}
	}
	return func(ctx context.Context, m Message, reply func([]byte) error) error {
		if h := byTopic[m.Topic]; h != nil {
			return h(ctx, m, reply)
		}
		return fmt.Errorf("topic: nothing is connected to %q", m.Topic)
	}
}

func handler(cmd *gowuwu.Command) Handler {
	var fromData []gowuwu.Field
	for _, f := range cmd.Fields {
		if _, ok := f.Tag.Lookup("key"); !ok {
			fromData = append(fromData, f)
		}
	}
	return func(ctx context.Context, m Message, reply func([]byte) error) error {
		data := gowuwu.ReadJSON(m.Data, fromData)
		return cmd.Run(context.WithValue(ctx, deliveryKey{}, delivery{m, reply}), gowuwu.Request{
			Channel: "topic",
			Meta:    func(key string) string { return m.Headers[key] },
			Read: func(f gowuwu.Field) (gowuwu.Raw, bool, error) {
				if _, ok := f.Tag.Lookup("key"); ok {
					return gowuwu.Raw{Text: []string{m.Key}}, true, nil
				}
				return data(f)
			},
		}, func(out any) error { // once, or once for every item of a stream
			if out == nil {
				return nil
			}
			b, err := gowuwu.JSON(out)
			if err != nil {
				return err
			}
			return reply(b)
		})
	}
}
