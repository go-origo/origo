package ws

import (
	"context"
	"errors"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
)

type blockedBroker struct {
	*trackedBroker
	release chan struct{}
	calls   int
}

func (b *blockedBroker) Subscribe(ctx context.Context, topic string, deliver func([]byte)) (func(), error) {
	b.calls++
	unsub, err := b.trackedBroker.Subscribe(ctx, topic, deliver)
	if err != nil {
		return nil, err
	}
	<-b.release
	if b.failSub.Load() {
		unsub()
		return nil, errors.New("setup failed")
	}
	return unsub, nil
}

func TestConcurrentSubscribe(t *testing.T) {
	for _, tc := range []struct{ name, code string }{
		{"success", ""},
		{"failure", "broker_unavailable"},
		{"unsubscribe", "subscription_canceled"},
		{"shutdown", "shutting_down"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			broker := &blockedBroker{trackedBroker: newTrackedBroker()}
			_, server, _ := newPubSubServer(t, broker, Config{MaxSubscriptions: 1})
			synctest.Test(t, func(t *testing.T) {
				broker.release = make(chan struct{})
				cs := newConnSubs(8, func() {}, func() {})
				r := httptest.NewRequest("GET", "/", nil)
				r.Header.Set("X-Token", "ada")
				req := request{ID: []byte("1"), Input: []byte(`{"topic":"todo.updated","input":{"id":7}}`)}
				replies := [2]chan string{make(chan string, 1), make(chan string, 1)}
				for i, id := range []string{"1", "2"} {
					call := req
					call.ID = []byte(id)
					go func() { replies[i] <- string(server.handleSubscribe(t.Context(), r, opText, call, cs)) }()
					synctest.Wait()
				}
				if broker.calls != 1 || (len(replies[0])+len(replies[1])) != 0 {
					t.Errorf("pending calls = %d, replies = %d, want 1 and 0", broker.calls, (len(replies[0]) + len(replies[1])))
				}
				other := request{ID: []byte("4"), Input: []byte(`{"topic":"todo.updated","input":{"id":8}}`)}
				if got := server.handleSubscribe(t.Context(), r, opText, other, cs); !strings.Contains(string(got), "too_many_subscriptions") {
					t.Errorf("second key while pending = %s", got)
				}
				switch tc.name {
				case "success":
					if err := broker.Publish(t.Context(), "todo.updated/7", []byte("{}")); err != nil {
						t.Fatal(err)
					}
					if len(cs.outbound) != 1 {
						t.Errorf("pushes = %d, want 1", len(cs.outbound))
					}
				case "failure":
					broker.failSub.Store(true)
				case "unsubscribe":
					server.handleUnsubscribe(request{ID: []byte("3"), Input: []byte(`{"topic":"todo.updated","key":"7"}`)}, cs)
				case "shutdown":
					cs.closeAll()
				}
				if tc.name == "unsubscribe" || tc.name == "shutdown" {
					if err := broker.Publish(t.Context(), "todo.updated/7", []byte("{}")); err != nil {
						t.Fatal(err)
					}
					if len(cs.outbound) != 0 {
						t.Error("push after cancellation")
					}
				}
				close(broker.release)
				synctest.Wait()
				want := `"output":{"topic":"todo.updated","key":"7"}`
				if tc.code != "" {
					want = `"code":"` + tc.code + `"`
				}
				for i, reply := range replies {
					response := <-reply
					if !strings.Contains(response, want) {
						t.Errorf("unexpected response %s", response)
					}
					if !strings.Contains(response, `"id":`+strconv.Itoa(i+1)+",") {
						t.Errorf("unexpected request ID in %s", response)
					}
				}
				if tc.code != "" && broker.active.Load() != 0 {
					t.Error("subscription still active")
				}
				if tc.name == "failure" || tc.name == "unsubscribe" {
					broker.failSub.Store(false)
					if got := server.handleSubscribe(t.Context(), r, opText, req, cs); !strings.Contains(string(got), `"output":`) {
						t.Errorf("retry = %s", got)
					}
				}
				cs.closeAll()
				if broker.active.Load() != 0 {
					t.Error("subscription leaked")
				}
			})
		})
	}
}
