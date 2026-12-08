package grpc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"unicode/utf8"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	_ "google.golang.org/grpc/encoding/gzip" // Register gzip for incoming and outgoing messages.
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

//nolint:revive // grpc.MethodDesc fixes the handler parameter order.
func (m *method) handle(service any, ctx context.Context, decode func(any) error, interceptor grpc.UnaryServerInterceptor) (any, error) {
	in := dynamicpb.NewMessage(m.request)
	if err := decode(in); err != nil {
		if status.Code(err) == codes.Internal {
			return nil, status.Error(codes.InvalidArgument, "invalid protobuf request")
		}
		return nil, err
	}
	if interceptor == nil {
		return m.run(ctx, in)
	}
	out, err := interceptor(ctx, in, &grpc.UnaryServerInfo{
		Server: service, FullMethod: "/" + m.service + "/" + m.name,
	}, func(ctx context.Context, req any) (any, error) {
		in, ok := req.(*dynamicpb.Message)
		if !ok || in == nil || in.Descriptor() != m.request {
			slog.ErrorContext(ctx, "gRPC interceptor passed an invalid request", "command", m.cmd.String(), "type", fmt.Sprintf("%T", req))
			return nil, status.Error(codes.Internal, "internal error")
		}
		return m.run(ctx, in)
	})
	if code := status.Code(err); code == codes.Internal || code == codes.Unknown {
		slog.ErrorContext(ctx, "gRPC interceptor failed", "command", m.cmd.String(), "error", err)
	}
	return out, err
}

var metadataKey = regexp.MustCompile(`^[0-9a-z_.-]+$`)

func validMetadata(name, value string) bool {
	if !metadataKey.MatchString(name) {
		return false
	}
	if !strings.HasSuffix(name, "-bin") {
		for i := range len(value) {
			if value[i] < 0x20 || value[i] > 0x7E {
				return false
			}
		}
	}
	return true
}

func (m *method) run(ctx context.Context, in *dynamicpb.Message) (any, error) {
	if !m.allowUnknown && len(in.GetUnknown()) != 0 {
		return nil, status.Error(codes.InvalidArgument, "unknown protobuf fields")
	}
	incoming, _ := metadata.FromIncomingContext(ctx)
	var headersMu sync.Mutex
	var outgoing metadata.MD
	out, err := m.cmd.Run(channel.Key{}, ctx, "grpc", channel.Request{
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
			headersMu.Lock()
			defer headersMu.Unlock()
			if outgoing == nil {
				outgoing = metadata.MD{}
			}
			if add {
				outgoing.Append(name, value)
			} else {
				outgoing.Set(name, value)
			}
		},
	})
	headersMu.Lock()
	headers := outgoing
	outgoing = nil
	headersMu.Unlock()
	if len(headers) > 0 {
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
	reply := dynamicpb.NewMessage(m.response)
	if len(m.output.fields) == 0 {
		return reply, nil
	}
	value := reflect.ValueOf(m.cmd.Output().Of(out))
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

var errorCodes = map[core.Category]codes.Code{
	core.CategoryInvalid:         codes.InvalidArgument,
	core.CategoryUnauthenticated: codes.Unauthenticated,
	core.CategoryForbidden:       codes.PermissionDenied,
	core.CategoryNotFound:        codes.NotFound,
	core.CategoryConflict:        codes.AlreadyExists,
	core.CategoryLimited:         codes.ResourceExhausted,
	core.CategoryUnavailable:     codes.Unavailable,
	core.CategoryTimeout:         codes.DeadlineExceeded,
	core.CategoryInternal:        codes.Internal,
}

func rpcError(ctx context.Context, err error) error {
	e, ok := errors.AsType[*core.Error](err)
	if !ok || e == nil || errorCodes[e.Category] == codes.OK {
		return status.Error(codes.Internal, "internal error")
	}
	st := status.New(errorCodes[e.Category], e.Message)
	info := &errdetails.ErrorInfo{Reason: e.Code, Domain: "origo"}
	for _, f := range e.Body() {
		value := e.Value(f)
		var encoded string
		if value.Kind() == reflect.String && utf8.ValidString(value.String()) {
			encoded = value.String()
		} else {
			data, err := channel.MarshalJSON(value.Interface())
			if err != nil {
				slog.ErrorContext(ctx, "gRPC error detail encoding failed", "code", e.Code, "field", f.Name, "error", err)
				continue
			}
			encoded = string(data)
		}
		if info.Metadata == nil {
			info.Metadata = make(map[string]string)
		}
		info.Metadata[f.Name] = encoded
	}
	if len(e.Fields) != 0 {
		detail := &errdetails.BadRequest{}
		for _, field := range e.Fields {
			detail.FieldViolations = append(detail.FieldViolations, &errdetails.BadRequest_FieldViolation{
				Field: field.Field, Description: field.Message,
			})
		}
		if withDetails, err := st.WithDetails(detail); err == nil {
			st = withDetails
		}
	}
	if withDetails, err := st.WithDetails(info); err == nil {
		st = withDetails
	} else {
		slog.ErrorContext(ctx, "gRPC error details failed", "code", e.Code, "error", err)
	}
	return st.Err()
}
