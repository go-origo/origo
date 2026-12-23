package grpc

import (
	"context"
	"log/slog"
	"reflect"
	"strings"
	"sync"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

// responseHeaders collects SetResponseHeader calls until the headers are sent.
type responseHeaders struct {
	mu   sync.Mutex
	md   metadata.MD
	sent bool
}

func (h *responseHeaders) take() metadata.MD {
	h.mu.Lock()
	defer h.mu.Unlock()
	md := h.md
	h.md, h.sent = nil, true
	return md
}

func (m *method) channelRequest(ctx context.Context, in *dynamicpb.Message, h *responseHeaders) channel.Request {
	incoming, _ := metadata.FromIncomingContext(ctx)
	remote := ""
	if p, ok := peer.FromContext(ctx); ok && p.Addr != nil {
		remote = p.Addr.String()
	}
	return channel.Request{
		RemoteAddr: remote,
		Read: func(name string) (channel.Raw, bool, error) {
			f, ok := m.fields[name]
			if !ok {
				return channel.Raw{}, false, nil
			}
			fd := f.fd
			if !in.Has(fd) {
				return channel.Raw{}, false, nil
			}
			value := reflect.New(f.value.typ).Elem()
			if err := decodeValue(value, in.Get(fd), f.value, 0, m.allowUnknown); err != nil {
				return channel.Raw{}, false, core.ValidationErrors(core.FieldError{Field: name, Message: err.Error()})
			}
			return channel.Raw{Value: value}, true, nil
		},
		Outside: func(kind, name string) ([]string, bool) {
			if kind != "header" {
				return nil, false
			}
			v := incoming.Get(name)
			return v, len(v) != 0
		},
		ResponseHeader: func(name, value string, add bool) {
			name = strings.ToLower(name)
			if !validMetadata(name, value) {
				slog.WarnContext(ctx, "ignoring invalid gRPC response metadata", "command", m.cmd.String(), "key", name)
				return
			}
			h.mu.Lock()
			defer h.mu.Unlock()
			if h.sent {
				slog.WarnContext(ctx, "ignoring gRPC response metadata set after the first stream item", "command", m.cmd.String(), "key", name)
				return
			}
			if h.md == nil {
				h.md = metadata.MD{}
			}
			if add {
				h.md.Append(name, value)
			} else {
				h.md.Set(name, value)
			}
		},
	}
}

func (m *method) run(ctx context.Context, in *dynamicpb.Message) (any, error) {
	if !m.allowUnknown && len(in.GetUnknown()) != 0 {
		return nil, status.Error(codes.InvalidArgument, "unknown protobuf fields")
	}
	var h responseHeaders
	out, err := m.cmd.Run(channel.Key{}, ctx, "grpc", m.channelRequest(ctx, in, &h))
	if headers := h.take(); len(headers) > 0 {
		if headerErr := grpc.SetHeader(ctx, headers); headerErr != nil {
			slog.ErrorContext(ctx, "gRPC response headers failed", "command", m.cmd.String(), "error", headerErr)
			if err == nil {
				return nil, status.Error(codes.Internal, "internal error")
			}
		}
	}
	if err != nil {
		return nil, rpcError(ctx, err)
	}
	reply, err := m.encode(ctx, m.cmd.Output().Of(out))
	if err != nil {
		return nil, err
	}
	return reply, nil
}

func (m *method) encode(ctx context.Context, result any) (*dynamicpb.Message, error) {
	reply := dynamicpb.NewMessage(m.response)
	if len(m.output.fields) == 0 {
		return reply, nil
	}
	value := reflect.ValueOf(result)
	if m.unwrapOutput {
		if value.IsNil() {
			return reply, nil
		}
		value = value.Elem()
	}
	if err := encodeMessage(reply, m.output, value, 0); err != nil {
		slog.ErrorContext(ctx, "gRPC response encoding failed", "command", m.cmd.String(), "error", err)
		return nil, status.Error(codes.Internal, "internal error")
	}
	return reply, nil
}

// handleStream serves a stream command: one request message, then one response
// message per item, and the command's failure as the final status.
func (m *method) handleStream(_ any, stream grpc.ServerStream) error {
	in := dynamicpb.NewMessage(m.request)
	if err := stream.RecvMsg(in); err != nil {
		if status.Code(err) == codes.Internal {
			return status.Error(codes.InvalidArgument, "invalid protobuf request")
		}
		return err
	}
	if !m.allowUnknown && len(in.GetUnknown()) != 0 {
		return status.Error(codes.InvalidArgument, "unknown protobuf fields")
	}
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()
	if m.stopping != nil {
		defer context.AfterFunc(m.stopping, cancel)()
	}
	var h responseHeaders
	sendHeaders := func() {
		if headers := h.take(); len(headers) > 0 {
			if err := stream.SetHeader(headers); err != nil {
				slog.ErrorContext(ctx, "gRPC response headers failed", "command", m.cmd.String(), "error", err)
			}
		}
	}
	err := m.cmd.RunStream(channel.Key{}, ctx, "grpc", m.channelRequest(ctx, in, &h), func(item any) error {
		sendHeaders()
		reply, err := m.encode(ctx, item)
		if err != nil {
			return core.Internal // encode logged it
		}
		return stream.SendMsg(reply)
	})
	sendHeaders()
	if err != nil {
		return rpcError(ctx, err)
	}
	return nil
}
