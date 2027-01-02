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

// Like core.Fanout, topicHub keeps the broker subscription until the last
// waiter or subscriber leaves. Here they share the encoded push as well.
type topicHub struct {
	mu     sync.Mutex
	topics map[subKey]*hubTopic
}

type hubTopic struct {
	key      subKey
	ready    chan struct{}
	err      error
	cancel   context.CancelFunc
	unsub    func()
	subs     map[*connSub]struct{}
	snapshot []*connSub
}

func (h *topicHub) subscribe(broker core.Broker, key subKey, brokerTopic string, sub *connSub) (func(), error) {
	if err := sub.ctx.Err(); err != nil {
		return nil, err
	}
	h.mu.Lock()
	if h.topics == nil {
		h.topics = make(map[subKey]*hubTopic)
	}
	ht := h.topics[key]
	if ht == nil {
		// The shared setup can outlive any one connection and its session.
		ctx, cancel := context.WithCancel(context.Background())
		ht = &hubTopic{
			key: key, ready: make(chan struct{}), cancel: cancel,
			subs: make(map[*connSub]struct{}),
		}
		h.topics[key] = ht
		go h.connect(ctx, broker, brokerTopic, ht)
	}
	ht.subs[sub] = struct{}{}
	ht.snapshot = nil
	h.mu.Unlock()

	select {
	case <-ht.ready:
	case <-sub.ctx.Done():
	}
	err := sub.ctx.Err()
	if err == nil {
		err = ht.err
	}
	if err != nil {
		h.remove(ht, sub)
		return nil, err
	}
	return func() { h.remove(ht, sub) }, nil
}

func (h *topicHub) connect(ctx context.Context, broker core.Broker, topic string, ht *hubTopic) {
	unsub, err := broker.Subscribe(ctx, topic, func(data []byte) {
		h.deliver(ht, data)
	})
	h.mu.Lock()
	ht.err = err
	// A retry may already own the topic if all waiters canceled during setup.
	if h.topics[ht.key] == ht {
		if err != nil {
			delete(h.topics, ht.key)
		} else {
			ht.unsub = unsub
			unsub = nil
		}
	}
	close(ht.ready)
	h.mu.Unlock()
	if err != nil {
		ht.cancel()
	} else if unsub != nil {
		unsub()
	}
}

func (h *topicHub) remove(ht *hubTopic, sub *connSub) {
	h.mu.Lock()
	delete(ht.subs, sub)
	ht.snapshot = nil
	if len(ht.subs) != 0 || h.topics[ht.key] != ht {
		h.mu.Unlock()
		return
	}
	delete(h.topics, ht.key)
	unsub := ht.unsub
	h.mu.Unlock()
	ht.cancel()
	if unsub != nil {
		unsub()
	}
}

func (h *topicHub) deliver(ht *hubTopic, data []byte) {
	// Reuse an immutable snapshot until membership changes. Encoding, compression
	// and closing a slow connection must not block subscription changes.
	h.mu.Lock()
	if ht.snapshot == nil {
		ht.snapshot = make([]*connSub, 0, len(ht.subs))
		for sub := range ht.subs {
			ht.snapshot = append(ht.snapshot, sub)
		}
	}
	subs := ht.snapshot
	h.mu.Unlock()

	plain := encodePush(ht.key.topic, ht.key.key, data)
	var compressed []byte
	for _, sub := range subs {
		if sub.ctx.Err() != nil {
			continue
		}
		if sub.deflate && len(plain) >= compressMin {
			if compressed == nil {
				compressed = deflate(plain)
			}
			sub.cs.enqueue(sub.op|rsv1Bit, compressed)
		} else {
			sub.cs.enqueue(sub.op, plain)
		}
	}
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
	ready   chan struct{}
	err     error
	cancel  context.CancelFunc
	ctx     context.Context
	cs      *connSubs
	op      byte
	deflate bool
	unsub   func()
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
	deflate      bool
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

	read, checkEmpty := core.JSONRequest(channel.Key{}, p.Input, ts.fieldSet)
	// Only the authorizer is part of this call: the subscription keeps ctx.
	authCtx := callContext(ctx)
	out, err := ts.sub.Authorizer.Run(channel.Key{}, authCtx, "ws", channel.Request{
		Read:       read,
		CheckEmpty: checkEmpty,
		RemoteAddr: r.RemoteAddr,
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
			ts.sub.Authorizer.ReportFailure(channel.Key{}, authCtx, "ws", "invalid output", errors.New("the authorizer of a keyed topic returned an empty key"), "topic", p.Topic)
			return encodeError(req.ID, core.Internal)
		}
	}

	sk := subKey{topic: p.Topic, key: key}
	brokerTopic := ts.sub.Event
	if ts.sub.Keyed {
		brokerTopic += "/" + key
	}
	if err := cs.subscribe(ctx, s, sk, brokerTopic, op); err != nil {
		return encodeError(req.ID, err)
	}
	return reply(req.ID, "output", encodeSubAck(p.Topic, key))
}

func (cs *connSubs) subscribe(ctx context.Context, s *Server, sk subKey, brokerTopic string, op byte) error {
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
	if len(cs.subs) >= s.cfg.MaxSubscriptions {
		cs.mu.Unlock()
		return errTooManySubscriptions
	}
	// Reserve the slot before Subscribe can deliver or another request can join.
	subCtx, cancel := context.WithCancel(ctx)
	sub := &connSub{
		ready: make(chan struct{}), ctx: subCtx, cancel: cancel,
		cs: cs, op: op, deflate: cs.deflate,
	}
	cs.subs[sk] = sub
	cs.mu.Unlock()

	unsub, err := s.hub.subscribe(s.broker, sk, brokerTopic, sub) //nolint:contextcheck // sub.ctx ends the wait; the shared setup outlives this connection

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
			slog.ErrorContext(ctx, "broker subscribe failed", "topic", brokerTopic, "error", err)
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
