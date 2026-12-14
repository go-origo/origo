// Package grpc exposes origo commands as unary gRPC methods, and stream
// commands as server-streaming methods.
package grpc

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	_ "google.golang.org/grpc/encoding/gzip" // Register gzip for incoming and outgoing messages.
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/reflection"
	reflectionv1 "google.golang.org/grpc/reflection/grpc_reflection_v1"
	reflectionv1alpha "google.golang.org/grpc/reflection/grpc_reflection_v1alpha"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	pb "google.golang.org/protobuf/types/descriptorpb"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

// Config configures a gRPC server. Zero values select the defaults; invalid
// negative values make Build fail. An app built by origo.New or origo.Run gets
// its gRPC channel from this package's module, configured by GRPC_* variables or
// origo.Section[grpc.Config]; New is for apps that add the channel themselves.
type Config struct {
	// AllowUnknownFields ignores unknown request fields, including nested messages.
	AllowUnknownFields   bool
	Addr                 string        // defaults to "127.0.0.1:9090"
	MaxRecvMsgSize       int           // bytes, zero uses the grpc-go default; negative is rejected
	MaxSendMsgSize       int           // bytes, zero uses the grpc-go default; negative is rejected
	MaxConcurrentStreams uint32        // per connection, defaults to 250
	ShutdownTimeout      time.Duration // defaults to 10 seconds; cannot be disabled, negative is rejected
	ServerOptions        []grpc.ServerOption
	Reflection           bool
	TLS                  *tls.Config // takes precedence over credentials in ServerOptions
	Health               bool        // registers grpc.health.v1.Health

	envErr error // an out-of-range GRPC_* value, reported by the module's Start
}

// Server is the gRPC channel.
type Server struct {
	attached atomic.Bool
	cfg      Config
	server   *grpc.Server
	health   *health.Server
	files    map[string][]byte
	// stopping is canceled when shutdown starts, so open server streams end
	// instead of holding GracefulStop until ShutdownTimeout.
	stopping context.Context
	stop     context.CancelFunc
}

// New creates a gRPC channel.
func New(cfg Config) *Server {
	if cfg.Addr == "" {
		cfg.Addr = "127.0.0.1:9090"
	}
	if cfg.ShutdownTimeout == 0 {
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

func (c *Config) validate() error {
	var errs []error
	if c.MaxRecvMsgSize < 0 {
		errs = append(errs, errors.New("grpc: MaxRecvMsgSize must be nonnegative"))
	}
	if c.MaxSendMsgSize < 0 {
		errs = append(errs, errors.New("grpc: MaxSendMsgSize must be nonnegative"))
	}
	if c.ShutdownTimeout < 0 {
		errs = append(errs, errors.New("grpc: ShutdownTimeout must be nonnegative"))
	}
	if c.TLS != nil && c.TLS.MinVersion != 0 && c.TLS.MinVersion < tls.VersionTLS12 {
		errs = append(errs, errors.New("grpc: minimum TLS version must be TLS 1.2 or newer"))
	}
	return errors.Join(errs...)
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

// ServerOf builds the app and returns its gRPC channel, for example to serve it
// on a listener of its own with ServeListener.
func ServerOf(app App) (*Server, error) {
	ch, err := app.Channel(channel.Key{}, "grpc")
	if err != nil {
		return nil, err
	}
	s, ok := ch.(*Server)
	if !ok || s.server == nil {
		return nil, errors.New("grpc: the app's grpc channel is not a *grpc.Server")
	}
	return s, nil
}

// ProtoFiles builds the app and returns one proto3 file per protobuf package.
func ProtoFiles(app App) (map[string][]byte, error) {
	s, err := ServerOf(app)
	if err != nil {
		return nil, err
	}
	files := make(map[string][]byte, len(s.files))
	for name, data := range s.files {
		files[name] = slices.Clone(data)
	}
	return files, nil
}

// AllowUnknownFieldsKey is the type of AllowUnknownFields.
type AllowUnknownFieldsKey struct{}

// AllowUnknownFields overrides Config.AllowUnknownFields for a method or a
// branch, in either direction: Set(grpc.AllowUnknownFields, true) lets one
// method accept fields from newer clients while the rest stay strict.
var AllowUnknownFields = AllowUnknownFieldsKey{}

type method struct {
	cmd               *core.Info
	service, name     string
	input, output     *messagePlan
	request, response protoreflect.MessageDescriptor
	fields            map[string]*fieldPlan
	unwrapOutput      bool
	allowUnknown      bool
	stopping          context.Context
}

type filePlan struct {
	desc     *pb.FileDescriptorProto
	services map[string][]*method
	messages map[string]*method
}

// Attach compiles protobuf descriptors and registers unary and server-streaming services during Build.
func (s *Server) Attach(_ channel.Key, b *core.Built) error {
	if !s.attached.CompareAndSwap(false, true) {
		return errors.New("grpc: channel already attached")
	}
	if err := s.cfg.validate(); err != nil {
		return err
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
		if v, ok := cmd.Value(AllowUnknownFields); ok {
			allow, isBool := v.(bool)
			if !isBool {
				errs = append(errs, fmt.Errorf("%s: grpc.AllowUnknownFields requires a bool value, got %T", cmd.At, v))
				continue
			}
			m.allowUnknown = allow
		}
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
	s.stopping, s.stop = context.WithCancel(context.Background())
	if s.cfg.Health {
		s.health = health.NewServer()
		healthpb.RegisterHealthServer(server, s.health)
	}
	for _, pkg := range slices.Sorted(maps.Keys(files)) {
		f := files[pkg]
		for _, name := range slices.Sorted(maps.Keys(f.services)) {
			desc := &grpc.ServiceDesc{ServiceName: name, HandlerType: (*any)(nil), Metadata: f.desc.GetName()}
			for _, m := range f.services[name] {
				m.stopping = s.stopping
				if m.cmd.Stream {
					desc.Streams = append(desc.Streams, grpc.StreamDesc{StreamName: m.name, Handler: m.handleStream, ServerStreams: true})
					continue
				}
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
				// A stream command answers with one response message per item.
				ServerStreaming: proto.Bool(m.cmd.Stream),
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
