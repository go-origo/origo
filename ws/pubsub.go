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
	errSubscriptionCanceled = core.ChannelError(channel.Key{}, core.CategoryConflict, "subscription_canceled", "subscription canceled")
	errBrokerUnavailable    = core.ChannelError(channel.Key{}, core.CategoryUnavailable, "broker_unavailable", "subscription unavailable")
	errBadSubscribe         = core.ChannelError(channel.Key{}, core.CategoryInvalid, "bad_request", `subscribe input is {"topic": string, "input": object}`)
	errBadUnsubscribe       = core.ChannelError(channel.Key{}, core.CategoryInvalid, "bad_request", `unsubscribe input is {"topic": string, "key": string}`)
)

func (s *Server) attachTopics(b *core.Built) error {
	s.broker = b.Broker(channel.Key{})
	if len(b.Subscriptions) > 0 && s.broker == nil {
		return errors.New("ws: origo.Config.Broker is required when events are subscribed")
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

type connSub struct {
	ready  chan struct{}
	err    error
	cancel context.CancelFunc
	unsub  func()
}

func (sub *connSub) stop() {
	sub.cancel()
	if sub.unsub != nil {
		sub.unsub()
	}
}

type connSubs struct {
	mu           sync.Mutex
	closed       bool
	subs         map[subKey]*connSub
	outbound     chan outFrame
	slowConsumer atomic.Bool
	cancel       context.CancelFunc
	stopConn     func()
}

func newConnSubs(maxPending int, cancel context.CancelFunc, stopConn func()) *connSubs {
	return &connSubs{
		subs:     make(map[subKey]*connSub),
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
	for _, sub := range all {
		sub.stop()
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
	brokerTopic := ts.sub.Event
	if ts.sub.Keyed {
		brokerTopic += "/" + key
	}
	if err := cs.subscribe(ctx, sk, s.cfg.MaxSubscriptions, s.broker, brokerTopic, op); err != nil {
		return encodeError(req.ID, err)
	}
	return reply(req.ID, "output", encodeSubAck(p.Topic, key))
}

func (cs *connSubs) subscribe(ctx context.Context, sk subKey, limit int, broker core.Broker, topic string, op byte) error {
	cs.mu.Lock()
	if cs.closed {
		cs.mu.Unlock()
		return errShuttingDown
	}
	if sub := cs.subs[sk]; sub != nil {
		cs.mu.Unlock()
		select {
		case <-sub.ready:
			return sub.err
		case <-ctx.Done():
			return errShuttingDown
		}
	}
	if len(cs.subs) >= limit {
		cs.mu.Unlock()
		return errTooManySubscriptions
	}
	// Reserve the slot before Subscribe can deliver or another request can join.
	subCtx, cancel := context.WithCancel(ctx)
	sub := &connSub{ready: make(chan struct{}), cancel: cancel}
	cs.subs[sk] = sub
	cs.mu.Unlock()

	unsub, err := broker.Subscribe(subCtx, topic, func(data []byte) {
		if subCtx.Err() == nil {
			cs.enqueue(op, encodePush(sk.topic, sk.key, data))
		}
	})

	cs.mu.Lock()
	switch {
	case cs.closed:
		sub.err = errShuttingDown
	case cs.subs[sk] != sub:
		// Unsubscribe may already have freed the slot for a new attempt.
		sub.err = errSubscriptionCanceled
	case err != nil:
		delete(cs.subs, sk)
		sub.err = errBrokerUnavailable
	default:
		sub.unsub = unsub
	}
	close(sub.ready)
	cs.mu.Unlock()

	if sub.err != nil {
		cancel()
		if err == nil && unsub != nil {
			unsub()
		}
		if errors.Is(sub.err, errBrokerUnavailable) {
			slog.ErrorContext(ctx, "broker subscribe failed", "topic", topic, "error", err)
		}
	}
	return sub.err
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
	sub := cs.subs[sk]
	delete(cs.subs, sk)
	cs.mu.Unlock()
	if sub != nil {
		sub.stop()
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
