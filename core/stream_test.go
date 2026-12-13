package core

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/go-origo/origo/internal/channel"
)

type streamIn struct {
	N int `json:"n"`
}

type streamGone struct{ NotFound[streamGone] }

func countStream(_ context.Context, in streamIn, s *Stream[int]) Err[streamGone] {
	for i := range in.N {
		if err := s.Send(i); err != nil {
			return err
		}
	}
	if in.N == 3 {
		return streamGone{}
	}
	return nil
}

func TestStreamCall(t *testing.T) {
	app := New(App{}, &testChannel{name: "ws"})
	cmd := app.WS("count").Stream(countStream)
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	if info := cmd.Info(); !info.Stream || info.Out != reflect.TypeFor[int]() {
		t.Fatalf("Stream=%v Out=%v", info.Stream, info.Out)
	}
	var got []int
	for v, err := range cmd.Call(context.Background(), streamIn{N: 2}) {
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, v)
	}
	if len(got) != 2 || got[1] != 1 {
		t.Fatalf("got %v", got)
	}

	var last error
	n := 0
	for _, err := range cmd.Call(context.Background(), streamIn{N: 3}) {
		n++
		last = err
	}
	if n != 4 || !errors.Is(last, streamGone{}) {
		t.Fatalf("n=%d last=%v", n, last)
	}

	n = 0
	for range cmd.Call(context.Background(), streamIn{N: 100}) {
		n++
		if n == 5 {
			break
		}
	}
	if n != 5 {
		t.Fatalf("n=%d", n)
	}
}

func TestStreamRunStream(t *testing.T) {
	app := New(App{}, &testChannel{name: "ws"})
	app.WS("count").Stream(countStream)
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	info := app.Commands()[0]
	if _, err := info.Run(channel.Key{}, context.Background(), "ws", channel.Request{}); err != Internal {
		t.Fatalf("Run on a stream: %v", err)
	}
	read := func(string) (channel.Raw, bool, error) { return channel.Raw{JSON: []byte("3")}, true, nil }
	var got []any
	err := info.RunStream(channel.Key{}, context.Background(), "ws", channel.Request{Read: read}, func(v any) error {
		got = append(got, v)
		return nil
	})
	var public *Error
	if !errors.As(err, &public) || public.Category != CategoryNotFound || len(got) != 3 {
		t.Fatalf("err=%v got=%v", err, got)
	}

	stop := errors.New("client gone")
	calls := 0
	err = info.RunStream(channel.Key{}, context.Background(), "ws", channel.Request{Read: read}, func(any) error {
		calls++
		return stop
	})
	if calls != 1 {
		t.Fatalf("send called %d times after an error", calls)
	}
	if err != nil {
		t.Fatalf("the command stops cleanly when the receiver is gone: %v", err)
	}
}

func TestStreamEncodeFailure(t *testing.T) {
	app := New(App{}, &testChannel{name: "ws"})
	app.WS("count").Stream(countStream)
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	read := func(string) (channel.Raw, bool, error) { return channel.Raw{JSON: []byte("2")}, true, nil }
	err := app.Commands()[0].RunStream(channel.Key{}, context.Background(), "ws", channel.Request{Read: read}, func(any) error {
		return Internal
	})
	if err != Internal {
		t.Fatalf("an item the channel can't encode must fail the stream: %v", err)
	}
}

func TestStreamSendAfterReturn(t *testing.T) {
	app := New(App{})
	var leaked *Stream[int]
	cmd := app.Stream(func(_ context.Context, _ NoInput, s *Stream[int]) NoErrors {
		leaked = s
		return nil
	})
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	for range cmd.Call(context.Background(), NoInput{}) {
		t.Fatal("no items expected")
	}
	if err := leaked.Send(1); !errors.Is(err, ErrStreamClosed) {
		t.Fatalf("Send after return: %v", err)
	}
}

func TestStreamConcurrentSend(t *testing.T) {
	app := New(App{})
	cmd := app.Stream(func(_ context.Context, _ NoInput, s *Stream[int]) NoErrors {
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Go(func() { _ = s.Send(i) })
		}
		wg.Wait()
		return nil
	})
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, err := range cmd.Call(context.Background(), NoInput{}) {
		if err != nil {
			t.Fatal(err)
		}
		n++
	}
	if n != 8 {
		t.Fatalf("n=%d", n)
	}
}

func TestStreamContextCanceled(t *testing.T) {
	app := New(App{})
	cmd := app.Timeout(20 * time.Millisecond).Stream(func(ctx context.Context, _ NoInput, s *Stream[int]) NoErrors {
		<-ctx.Done()
		if err := s.Send(1); err == nil {
			t.Error("Send after the deadline succeeded")
		}
		return nil
	})
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	for _, err := range cmd.Call(context.Background(), NoInput{}) {
		if err == nil {
			t.Fatal("no items expected")
		}
	}
}

func TestStreamBuildErrors(t *testing.T) {
	app := New(App{})
	app.Stream(func(context.Context, NoInput, *Stream[NoOutput]) NoErrors { return nil })
	requireError(t, app.Build(), "item type other than NoOutput")

	type reply struct {
		Body   int `result:"*"`
		Status int `http:"status=200"`
	}
	app2 := New(App{})
	app2.Stream(func(context.Context, NoInput, *Stream[reply]) NoErrors { return nil })
	requireError(t, app2.Build(), "can't have tags of a reply")

	app3 := New(App{})
	var nilStream func(context.Context, NoInput, *Stream[int]) NoErrors
	app3.Stream(nilStream)
	requireError(t, app3.Build(), "the command is nil")
}
