package core

import (
	"context"
	"errors"
	"iter"
	"reflect"
	"sync"

	"github.com/go-origo/origo/internal/channel"
)

// ErrStreamClosed is returned by Stream.Send after the command returned or the
// receiver stopped reading.
var ErrStreamClosed = errors.New("origo: stream closed")

type streamSinkKey struct{}

// Stream sends the items of a stream command. Send blocks until the channel has
// written the item, so a slow receiver slows the command down. Send is safe for
// concurrent use. Once it returns an error, every later Send returns it too: the
// command should return that error, and the stream then ends without a failure.
type Stream[T any] struct {
	mu   sync.Mutex
	ctx  context.Context
	send func(any) error
	err  error
}

// Send writes one item to the receiver.
func (s *Stream[T]) Send(item T) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	if err := s.ctx.Err(); err != nil {
		s.err = err
		return err
	}
	if err := s.send(item); err != nil {
		s.err = err
		return err
	}
	return nil
}

// ended reports whether failed is the error Send returned because the receiver is gone,
// which ends the stream cleanly. A *Error from the channel, such as Internal for an item
// that can't be encoded, still fails the stream.
func (s *Stream[T]) ended(failed error) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err == nil || !errors.Is(failed, s.err) {
		return false
	}
	_, public := errors.AsType[*Error](s.err)
	return !public
}

// close waits for an in-flight Send, so the channel never writes after the command returned.
func (s *Stream[T]) close() {
	s.mu.Lock()
	s.err = ErrStreamClosed
	s.mu.Unlock()
}

// StreamCommand is a registered command that sends a stream of typed items.
type StreamCommand[I, T any] struct {
	cmd *Command[I, NoOutput]
}

// Info returns the registered command's metadata. Its Out is the item type.
func (c *StreamCommand[I, T]) Info() *Info { return c.cmd.info }

// Call runs the stream command after a successful Build and yields its items.
// A failure of the command is yielded last, with the zero item. Breaking out of
// the loop makes the command's next Send return ErrStreamClosed.
func (c *StreamCommand[I, T]) Call(ctx context.Context, in I) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		stopped := false
		send := func(item any) error {
			if stopped {
				return ErrStreamClosed
			}
			if !yield(item.(T), nil) {
				stopped = true
				return ErrStreamClosed
			}
			return nil
		}
		if ctx == nil {
			ctx = context.Background()
		}
		_, err := c.cmd.Call(context.WithValue(ctx, streamSinkKey{}, send), in)
		if err != nil && !stopped {
			var zero T
			yield(zero, err)
		}
	}
}

// Stream closes the chain with a function that sends typed items through s.
// Input, validation, Before hooks and resolvers run once when the stream opens;
// With middleware wraps the whole stream. A Timeout bounds the whole stream too.
func (e *Ext[S]) Stream[I, T any, L Failures](f func(ctx context.Context, in I, s *Stream[T]) Result[L]) *StreamCommand[I, T] {
	var run func(context.Context, I) (NoOutput, Result[L])
	if f != nil {
		run = func(ctx context.Context, in I) (NoOutput, Result[L]) {
			send, _ := ctx.Value(streamSinkKey{}).(func(any) error)
			if send == nil {
				panic("origo: a stream command ran without a stream")
			}
			s := &Stream[T]{ctx: ctx, send: send}
			defer s.close()
			// The local assignment preserves the interface identity on Go 1.27.4.
			failed := f(ctx, in, s)
			if failed != nil && s.ended(failed) {
				return NoOutput{}, nil
			}
			return NoOutput{}, failed
		}
	}
	cmd := e.Command(run)
	cmd.info.Func = funcName(reflect.ValueOf(f))
	cmd.info.Out = reflect.TypeFor[T]()
	cmd.info.Stream = true
	return &StreamCommand[I, T]{cmd: cmd}
}

// Stream closes the chain with a stream command.
func (c *Core[S]) Stream[I, T any, L Failures](f func(ctx context.Context, in I, s *Stream[T]) Result[L]) *StreamCommand[I, T] {
	return c.Ext.Stream(f)
}

func (o *Output) checkStreamItem() error {
	switch {
	case o.err != nil:
		return o.err
	case o.Result == nil:
		return errors.New("a stream needs an item type other than NoOutput")
	case o.index != nil || o.status != nil || len(o.Headers) > 0:
		return errors.New("a stream item can't have tags of a reply: every item is a whole result")
	}
	return nil
}

// RunStream invokes a stream command through ch. send writes one item, the
// value Output().Of would return; it is never called after RunStream returns.
// send returns Internal for an item it can't encode, which fails the stream, and
// any other error when the receiver is gone, which ends it cleanly.
// SetResponseHeader goes straight to req.ResponseHeader, so a channel that has
// already written its headers ignores it. Once the app starts shutting down,
// the stream's context is canceled.
//
//nolint:contextcheck // defensive fallback to context.Background when a caller passes nil
func (c *Info) RunStream(_ channel.Key, ctx context.Context, ch string, req channel.Request, send func(any) error) error {
	if c == nil || !c.Stream || send == nil || !c.s.done.Load() || c.s.buildErr != nil {
		return Internal
	}
	v, ok := c.viewPtr(ch)
	if !ok || ch == "" {
		return Internal
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if stopping := c.s.stopping.Load(); stopping != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		defer context.AfterFunc(*stopping, cancel)()
	}
	rc := withRunContextCapture(context.WithValue(ctx, streamSinkKey{}, send), c, ch, req, v, false)
	src := source{origin: c, channel: ch, req: req, directBody: v.directBodyOK}
	if _, err := c.runAny(rc, src, v); err != nil {
		return c.public(rc, v, err, req.OnRawError, req.OnError)
	}
	return nil
}
