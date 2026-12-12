package ws

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

type topicSub struct {
	sub      *core.Subscription
	fieldSet *core.FieldSet
}

type topicInfo struct {
	Topic         string       `json:"topic"`
	Keyed         bool         `json:"keyed"`
	Summary       string       `json:"summary,omitzero"`
	Description   string       `json:"description,omitzero"`
	InputSchema   *core.Schema `json:"inputSchema"`
	PayloadSchema *core.Schema `json:"payloadSchema"`
}

type subscribeRequest struct {
	Topic string         `json:"topic"`
	Input jsontext.Value `json:"input"`
}

type unsubscribeRequest struct {
	Topic string `json:"topic"`
	Key   string `json:"key"`
}

type subKey struct {
	topic, key string
}

type outFrame struct {
	op      byte
	payload []byte
}

var (
	errUnknownTopic         = core.ChannelError(channel.Key{}, core.CategoryNotFound, "unknown_topic", "unknown topic")
	errTooManySubscriptions = core.ChannelError(channel.Key{}, core.CategoryLimited, "too_many_subscriptions", "too many subscriptions")
	errBrokerUnavailable    = core.ChannelError(channel.Key{}, core.CategoryUnavailable, "broker_unavailable", "subscription unavailable")
	errBadSubscribe         = core.ChannelError(channel.Key{}, core.CategoryInvalid, "bad_request", `subscribe input is {"topic": string, "input": object}`)
	errBadUnsubscribe       = core.ChannelError(channel.Key{}, core.CategoryInvalid, "bad_request", `unsubscribe input is {"topic": string, "key": string}`)
)

func (s *Server) attachTopics(b *core.Built) error {
	if s.cfg.Broker != nil {
		if err := b.AttachBroker(channel.Key{}, s.cfg.Broker); err != nil {
			return err
		}
	}
	if len(b.Subscriptions) > 0 && s.cfg.Broker == nil {
		return errors.New("ws: Config.Broker is required when events are subscribed")
	}
	var errs []error
	infos := []topicInfo{}
	for _, sub := range b.Subscriptions {
		cmd := sub.Authorizer
		view, ok := cmd.For("ws")
		if !ok {
			continue
		}
		var fields []core.Field
		for _, f := range view.Fields {
			if f.Normal("ws") {
				fields = append(fields, f)
			}
		}
		name := cmd.Address("ws")
		if prev, dup := s.topics[name]; dup {
			errs = append(errs, fmt.Errorf("%s: ws topic %q is already used at %s", cmd.At, name, prev.sub.Authorizer.At))
			continue
		}
		s.topics[name] = &topicSub{sub: sub, fieldSet: core.NewFieldSet(fields)}
		if s.cfg.DisableMethods {
			continue
		}
		in := b.Schemas("#/$defs/")
		ti := topicInfo{
			Topic:       name,
			Keyed:       sub.Keyed,
			Summary:     cmd.Doc.Summary,
			Description: cmd.Doc.Description,
			InputSchema: in.Object(fields),
		}
		if defs := in.Named(); len(defs) > 0 {
			ti.InputSchema.Defs = defs
		}
		if sub.Payload != nil {
			out := b.Schemas("#/$defs/")
			schema := *out.Type(sub.Payload)
			if defs := out.Named(); len(defs) > 0 {
				schema.Defs = defs
			}
			ti.PayloadSchema = &schema
		}
		infos = append(infos, ti)
	}
	if s.cfg.DisableMethods {
		return errors.Join(errs...)
	}
	slices.SortFunc(infos, func(a, b topicInfo) int { return strings.Compare(a.Topic, b.Topic) })
	list, err := channel.MarshalJSON(infos, json.Deterministic(true))
	if err != nil {
		errs = append(errs, fmt.Errorf("ws: %s: %w", topicsMethod, err))
	}
	s.topicsList = list
	return errors.Join(errs...)
}

type connSubs struct {
	mu           sync.Mutex
	closed       bool
	subs         map[subKey]func()
	outbound     chan outFrame
	slowConsumer atomic.Bool
	cancel       context.CancelFunc
	stopConn     func()
}

func newConnSubs(maxPending int, cancel context.CancelFunc, stopConn func()) *connSubs {
	return &connSubs{
		subs:     make(map[subKey]func()),
		outbound: make(chan outFrame, maxPending),
		cancel:   cancel,
		stopConn: stopConn,
	}
}

func (cs *connSubs) enqueue(op byte, payload []byte) {
	if cs.slowConsumer.Load() {
		return
	}
	select {
	case cs.outbound <- outFrame{op: op, payload: payload}:
	default:
		if cs.slowConsumer.CompareAndSwap(false, true) {
			cs.cancel()
			cs.stopConn()
		}
	}
}

func (cs *connSubs) closeAll() {
	cs.mu.Lock()
	cs.closed = true
	all := cs.subs
	cs.subs = nil
	cs.mu.Unlock()
	for _, unsub := range all {
		unsub()
	}
}

func (s *Server) handleSubscribe(ctx context.Context, r *http.Request, op byte, req request, cs *connSubs) []byte {
	raw := bytes.TrimSpace(req.Input)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return encodeError(req.ID, errBadSubscribe)
	}
	var p subscribeRequest
	if err := channel.UnmarshalJSONStrict(raw, &p); err != nil || p.Topic == "" {
		return encodeError(req.ID, errBadSubscribe)
	}
	ts := s.topics[p.Topic]
	if ts == nil {
		return encodeError(req.ID, errUnknownTopic)
	}

	in := bytes.TrimSpace(p.Input)
	if bytes.Equal(in, []byte("null")) {
		in = nil
	}
	var (
		read     func(string) (channel.Raw, bool, error)
		readErr  error
		readOnce bool
	)
	out, err := ts.sub.Authorizer.Run(channel.Key{}, ctx, "ws", channel.Request{
		Read: func(field string) (channel.Raw, bool, error) {
			if !readOnce {
				readOnce = true
				read, readErr = core.ReadJSONSet(channel.Key{}, in, ts.fieldSet)
			}
			if readErr != nil {
				return channel.Raw{}, false, readErr
			}
			return read(field)
		},
		CheckEmpty: func() error {
			if readOnce {
				return readErr
			}
			_, err := core.ReadJSONSet(channel.Key{}, in, nil)
			return err
		},
		Outside: func(kind, name string) ([]string, bool) {
			return handshakeOutside(r, kind, name)
		},
	})
	if err != nil {
		return encodeError(req.ID, err)
	}

	key := ""
	if ts.sub.Keyed {
		key, _ = out.(string)
		if key == "" {
			slog.ErrorContext(ctx, "keyed topic authorizer returned empty key", "topic", p.Topic)
			return encodeError(req.ID, core.Internal)
		}
	}

	sk := subKey{topic: p.Topic, key: key}
	cs.mu.Lock()
	if cs.closed {
		cs.mu.Unlock()
		return encodeError(req.ID, errShuttingDown)
	}
	if _, exists := cs.subs[sk]; exists {
		cs.mu.Unlock()
		return reply(req.ID, "output", encodeSubAck(p.Topic, key))
	}
	if len(cs.subs) >= s.cfg.MaxSubscriptions {
		cs.mu.Unlock()
		return encodeError(req.ID, errTooManySubscriptions)
	}
	cs.mu.Unlock()

	brokerTopic := ts.sub.Event
	if ts.sub.Keyed {
		brokerTopic = ts.sub.Event + "/" + key
	}
	unsub, subErr := s.cfg.Broker.Subscribe(ctx, brokerTopic, func(data []byte) {
		cs.enqueue(op, encodePush(p.Topic, key, data))
	})
	if subErr != nil {
		slog.ErrorContext(ctx, "broker subscribe failed", "topic", brokerTopic, "error", subErr)
		return encodeError(req.ID, errBrokerUnavailable)
	}

	cs.mu.Lock()
	switch {
	case cs.closed:
		cs.mu.Unlock()
		unsub()
		return encodeError(req.ID, errShuttingDown)
	case cs.subs[sk] != nil:
		cs.mu.Unlock()
		unsub()
		return reply(req.ID, "output", encodeSubAck(p.Topic, key))
	case len(cs.subs) >= s.cfg.MaxSubscriptions:
		cs.mu.Unlock()
		unsub()
		return encodeError(req.ID, errTooManySubscriptions)
	default:
		cs.subs[sk] = unsub
		cs.mu.Unlock()
		return reply(req.ID, "output", encodeSubAck(p.Topic, key))
	}
}

func (s *Server) handleUnsubscribe(req request, cs *connSubs) []byte {
	raw := bytes.TrimSpace(req.Input)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return encodeError(req.ID, errBadUnsubscribe)
	}
	var p unsubscribeRequest
	if err := channel.UnmarshalJSONStrict(raw, &p); err != nil || p.Topic == "" {
		return encodeError(req.ID, errBadUnsubscribe)
	}
	ts := s.topics[p.Topic]
	if ts == nil {
		return encodeError(req.ID, errUnknownTopic)
	}
	if (ts.sub.Keyed && p.Key == "") || (!ts.sub.Keyed && p.Key != "") {
		return encodeError(req.ID, errBadUnsubscribe)
	}
	sk := subKey{topic: p.Topic, key: p.Key}
	cs.mu.Lock()
	unsub := cs.subs[sk]
	delete(cs.subs, sk)
	cs.mu.Unlock()
	if unsub != nil {
		unsub()
	}
	return reply(req.ID, "output", encodeSubAck(p.Topic, p.Key))
}

func handshakeOutside(r *http.Request, kind, name string) ([]string, bool) {
	var v []string
	switch kind {
	case "header":
		v = r.Header.Values(name)
	case "cookie":
		for _, c := range r.CookiesNamed(name) {
			v = append(v, c.Value)
		}
	}
	return v, len(v) > 0
}

func encodeSubAck(topic, key string) []byte {
	var buf bytes.Buffer
	buf.WriteString(`{"topic":`)
	channel.AppendJSONString(&buf, topic)
	if key != "" {
		buf.WriteString(`,"key":`)
		channel.AppendJSONString(&buf, key)
	}
	buf.WriteByte('}')
	return buf.Bytes()
}

func encodePush(topic, key string, data []byte) []byte {
	var buf bytes.Buffer
	buf.WriteString(`{"topic":`)
	channel.AppendJSONString(&buf, topic)
	if key != "" {
		buf.WriteString(`,"key":`)
		channel.AppendJSONString(&buf, key)
	}
	buf.WriteString(`,"data":`)
	if len(bytes.TrimSpace(data)) == 0 {
		buf.WriteString("null")
	} else {
		buf.Write(data)
	}
	buf.WriteByte('}')
	return buf.Bytes()
}
