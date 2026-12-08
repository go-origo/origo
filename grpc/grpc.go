// Package grpc exposes origo commands as unary gRPC methods.
package grpc

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	_ "google.golang.org/grpc/encoding/gzip" // Register gzip for incoming and outgoing messages.
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/reflection"
	reflectionv1 "google.golang.org/grpc/reflection/grpc_reflection_v1"
	reflectionv1alpha "google.golang.org/grpc/reflection/grpc_reflection_v1alpha"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	pb "google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

// Config configures a unary gRPC server.
type Config struct {
	// AllowUnknownFields ignores unknown request fields, including nested messages.
	AllowUnknownFields   bool
	Addr                 string        // defaults to ":9090"
	MaxRecvMsgSize       int           // bytes, zero uses the grpc-go default
	MaxSendMsgSize       int           // bytes, zero uses the grpc-go default
	MaxConcurrentStreams uint32        // per connection, defaults to 250
	ShutdownTimeout      time.Duration // defaults to 10 seconds
	ServerOptions        []grpc.ServerOption
	Reflection           bool
	TLS                  *tls.Config // takes precedence over credentials in ServerOptions
	Health               bool        // registers grpc.health.v1.Health
}

// Server is the gRPC channel.
type Server struct {
	attached atomic.Bool
	cfg      Config
	server   *grpc.Server
	health   *health.Server
	files    map[string][]byte
}

// New creates a gRPC channel.
func New(cfg Config) *Server {
	if cfg.Addr == "" {
		cfg.Addr = ":9090"
	}
	if cfg.ShutdownTimeout <= 0 {
		cfg.ShutdownTimeout = 10 * time.Second
	}
	if cfg.MaxConcurrentStreams == 0 {
		cfg.MaxConcurrentStreams = 250
	}
	if cfg.TLS != nil {
		cfg.TLS = cfg.TLS.Clone()
	}
	cfg.ServerOptions = slices.Clone(cfg.ServerOptions)
	return &Server{cfg: cfg}
}

// Name returns the channel name.
func (*Server) Name() string { return "grpc" }

// App is a origo app with a gRPC channel.
type App interface {
	Channel(channel.Key, string) (core.Channel, error)
}

// Proto builds the app and returns its proto3 definition. Use ProtoFiles for
// apps with services in multiple protobuf packages.
func Proto(app App) ([]byte, error) {
	files, err := ProtoFiles(app)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, errors.New("grpc: no gRPC commands registered")
	}
	if len(files) == 1 {
		for _, data := range files {
			return data, nil
		}
	}
	return nil, errors.New("grpc: multiple protobuf packages; use ProtoFiles")
}

// ProtoFiles builds the app and returns one proto3 file per protobuf package.
func ProtoFiles(app App) (map[string][]byte, error) {
	ch, err := app.Channel(channel.Key{}, "grpc")
	if err != nil {
		return nil, err
	}
	s, ok := ch.(*Server)
	if !ok || s.server == nil {
		return nil, errors.New("grpc: the app's grpc channel is not a *grpc.Server")
	}
	files := make(map[string][]byte, len(s.files))
	for name, data := range s.files {
		files[name] = slices.Clone(data)
	}
	return files, nil
}

type method struct {
	cmd               *core.Info
	service, name     string
	input, output     *messagePlan
	request, response protoreflect.MessageDescriptor
	fields            map[string]*fieldPlan
	unwrapOutput      bool
	allowUnknown      bool
}

type filePlan struct {
	desc     *pb.FileDescriptorProto
	services map[string][]*method
	messages map[string]*method
}

// Attach compiles protobuf descriptors and registers unary services during Build.
func (s *Server) Attach(_ channel.Key, b *core.Built) error {
	if !s.attached.CompareAndSwap(false, true) {
		return errors.New("grpc: channel already attached")
	}
	if s.cfg.MaxRecvMsgSize < 0 || s.cfg.MaxSendMsgSize < 0 {
		return errors.New("grpc: MaxRecvMsgSize and MaxSendMsgSize must be nonnegative")
	}
	if s.cfg.TLS != nil && s.cfg.TLS.MinVersion != 0 && s.cfg.TLS.MinVersion < tls.VersionTLS12 {
		return errors.New("grpc: minimum TLS version must be TLS 1.2 or newer")
	}
	files := make(map[string]*filePlan)
	var errs []error
	for _, cmd := range b.Commands {
		m, pkg, err := compileMethod(cmd)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", cmd.At, err))
			continue
		}
		m.allowUnknown = s.cfg.AllowUnknownFields
		if s.cfg.Health && m.service == healthpb.Health_ServiceDesc.ServiceName {
			errs = append(errs, fmt.Errorf("%s: gRPC service name %q is reserved for health", cmd.At, m.service))
			continue
		}
		f := files[pkg]
		if f == nil {
			f = newFile(pkg)
			files[pkg] = f
		}
		if prev := f.messages[m.input.name]; prev != nil {
			errs = append(errs, fmt.Errorf("%s: gRPC method %s/%s and %s/%s at %s generate the same protobuf message %q",
				cmd.At, m.service, m.name, prev.service, prev.name, prev.cmd.At, m.input.name))
			continue
		}
		f.messages[m.input.name] = m
		f.services[m.service] = append(f.services[m.service], m)
	}
	resolver := descriptorResolver{files: new(protoregistry.Files)}
	output := make(map[string][]byte, len(files))
	for _, pkg := range slices.Sorted(maps.Keys(files)) {
		f := files[pkg]
		fd, err := f.build(resolver)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		output[fd.Path()] = renderFile(fd)
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}

	opts := append([]grpc.ServerOption{grpc.MaxConcurrentStreams(s.cfg.MaxConcurrentStreams)}, s.cfg.ServerOptions...)
	if s.cfg.MaxRecvMsgSize != 0 {
		opts = append(opts, grpc.MaxRecvMsgSize(s.cfg.MaxRecvMsgSize))
	}
	if s.cfg.MaxSendMsgSize != 0 {
		opts = append(opts, grpc.MaxSendMsgSize(s.cfg.MaxSendMsgSize))
	}
	if s.cfg.TLS != nil {
		opts = append(opts, grpc.Creds(credentials.NewTLS(s.cfg.TLS)))
	}
	server := grpc.NewServer(opts...)
	if s.cfg.Health {
		s.health = health.NewServer()
		healthpb.RegisterHealthServer(server, s.health)
	}
	for _, pkg := range slices.Sorted(maps.Keys(files)) {
		f := files[pkg]
		for _, name := range slices.Sorted(maps.Keys(f.services)) {
			desc := &grpc.ServiceDesc{ServiceName: name, HandlerType: (*any)(nil), Metadata: f.desc.GetName()}
			for _, m := range f.services[name] {
				desc.Methods = append(desc.Methods, grpc.MethodDesc{MethodName: m.name, Handler: m.handle})
			}
			server.RegisterService(desc, s)
			if s.health != nil {
				s.health.SetServingStatus(name, healthpb.HealthCheckResponse_SERVING)
			}
		}
	}
	if s.cfg.Reflection {
		opts := reflection.ServerOptions{Services: server, DescriptorResolver: resolver}
		reflectionv1.RegisterServerReflectionServer(server, reflection.NewServerV1(opts))
		reflectionv1alpha.RegisterServerReflectionServer(server, reflection.NewServer(opts))
	}
	s.server, s.files = server, output
	return nil
}

func compileMethod(cmd *core.Info) (*method, string, error) {
	address := cmd.Address("grpc")
	service, name, ok := strings.Cut(address, "/")
	if !ok || !identifier.MatchString(name) {
		return nil, "", fmt.Errorf("grpc address %q must be Service/Method or package.Service/Method", address)
	}
	for part := range strings.SplitSeq(service, ".") {
		if !identifier.MatchString(part) {
			return nil, "", fmt.Errorf("invalid gRPC service name %q", service)
		}
	}
	if service == "grpc.reflection.v1.ServerReflection" || service == "grpc.reflection.v1alpha.ServerReflection" {
		return nil, "", fmt.Errorf("gRPC service name %q is reserved for reflection", service)
	}
	pkg, short, qualified := splitName(service)
	base := short + "_" + name
	if qualified {
		base = pkg + "." + base
	}
	view, _ := cmd.For("grpc")
	in, inErr := requestSchema(base+"Request", view)
	t := cmd.Output().Result
	out, outErr := responseSchema(base+"Response", t)
	if err := errors.Join(inErr, outErr); err != nil {
		return nil, "", err
	}
	fields := make(map[string]*fieldPlan, len(in.fields))
	for i := range in.fields {
		f := &in.fields[i]
		fields[f.name] = f
	}
	unwrap := t != nil && t.Kind() == reflect.Pointer && t.Elem().Kind() == reflect.Struct && t.Elem() != timeType
	return &method{cmd: cmd, service: service, name: name, input: in, output: out, fields: fields, unwrapOutput: unwrap}, pkg, nil
}

func newFile(pkg string) *filePlan {
	name := "api.proto"
	if pkg != "" {
		name = strings.ReplaceAll(pkg, ".", "/") + "/api.proto"
	}
	return &filePlan{
		desc:     &pb.FileDescriptorProto{Name: proto.String(name), Package: proto.String(pkg), Syntax: proto.String("proto3")},
		services: make(map[string][]*method),
		messages: make(map[string]*method),
	}
}

func (f *filePlan) build(resolver descriptorResolver) (protoreflect.FileDescriptor, error) {
	var first *method
	for _, service := range slices.Sorted(maps.Keys(f.services)) {
		methods := f.services[service]
		slices.SortFunc(methods, func(a, b *method) int { return strings.Compare(a.name, b.name) })
		_, short, _ := splitName(service)
		sd := &pb.ServiceDescriptorProto{Name: proto.String(short)}
		f.desc.Service = append(f.desc.Service, sd)
		for _, m := range methods {
			if first == nil {
				first = m
			}
			f.desc.MessageType = append(f.desc.MessageType, m.input.desc, m.output.desc)
			sd.Method = append(sd.Method, &pb.MethodDescriptorProto{
				Name:       proto.String(m.name),
				InputType:  proto.String("." + m.input.name),
				OutputType: proto.String("." + m.output.name),
			})
		}
	}
	fd, err := buildFile(f.desc, resolver)
	if err == nil {
		err = resolver.files.RegisterFile(fd)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: protobuf descriptor %s: %w", first.cmd.At, f.desc.GetName(), err)
	}
	for _, methods := range f.services {
		for _, m := range methods {
			m.request = fd.Messages().ByName(protoreflect.Name(m.input.desc.GetName()))
			m.response = fd.Messages().ByName(protoreflect.Name(m.output.desc.GetName()))
			m.input.bind(m.request)
			m.output.bind(m.response)
		}
	}
	return fd, nil
}

// Serve listens until the app shuts down or the listener fails.
func (s *Server) Serve(_ channel.Key, ctx context.Context) error {
	if s.server == nil {
		return errors.New("grpc: Build must succeed before Serve")
	}
	var lc net.ListenConfig
	listener, err := lc.Listen(ctx, "tcp", s.cfg.Addr)
	if err != nil {
		return err
	}
	return s.ServeListener(ctx, listener)
}

// ErrShutdownTimeout indicates that graceful shutdown expired and the server was stopped.
var ErrShutdownTimeout = errors.New("grpc: shutdown timed out")

// ServeListener serves a built channel on listener until shutdown or a listener error.
func (s *Server) ServeListener(ctx context.Context, listener net.Listener) error {
	if s.server == nil {
		return errors.New("grpc: Build must succeed before ServeListener")
	}
	exited := make(chan struct{})
	drained := make(chan struct{})
	timedOut := false
	go func() {
		defer close(drained)
		select {
		case <-exited:
			if s.health != nil {
				s.health.Shutdown()
			}
			return
		case <-ctx.Done():
		}
		if s.health != nil {
			s.health.Shutdown()
		}
		done := make(chan struct{})
		go func() {
			s.server.GracefulStop()
			close(done)
		}()
		timer := time.NewTimer(s.cfg.ShutdownTimeout)
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
			timedOut = true
			s.server.Stop()
		}
	}()
	err := s.server.Serve(listener)
	close(exited)
	<-drained
	if timedOut {
		return ErrShutdownTimeout
	}
	if errors.Is(err, grpc.ErrServerStopped) && ctx.Err() != nil {
		return nil //nolint:nilerr // graceful stop after context cancellation is expected
	}
	return err
}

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
