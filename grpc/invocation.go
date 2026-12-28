package grpc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"regexp"
	"strings"
	"unicode/utf8"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	_ "google.golang.org/grpc/encoding/gzip" // Register gzip for incoming and outgoing messages.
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
	var failed error // of the command, which core reported
	out, err := interceptor(ctx, in, &grpc.UnaryServerInfo{
		Server: service, FullMethod: "/" + m.service + "/" + m.name,
	}, func(ctx context.Context, req any) (any, error) {
		in, ok := req.(*dynamicpb.Message)
		if !ok || in == nil || in.Descriptor() != m.request {
			m.cmd.ReportFailure(channel.Key{}, ctx, "grpc", "gRPC interceptor failed", fmt.Errorf("it passed an invalid request of type %T", req))
			failed = status.Error(codes.Internal, "internal error")
			return nil, failed
		}
		var out any
		out, failed = m.run(ctx, in)
		return out, failed
	})
	if code := status.Code(err); (code == codes.Internal || code == codes.Unknown) && (failed == nil || !errors.Is(err, failed)) {
		m.cmd.ReportFailure(channel.Key{}, ctx, "grpc", "gRPC interceptor failed", err)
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
	if !ok || e == nil || errorCodes[e.Base()] == codes.OK {
		return status.Error(codes.Internal, "internal error")
	}
	st := status.New(errorCodes[e.Base()], e.Message)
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
