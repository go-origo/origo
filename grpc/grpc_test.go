package grpc

import (
	"bytes"
	"context"
	"errors"
	"math"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	reflectionv1 "google.golang.org/grpc/reflection/grpc_reflection_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	pb "google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/go-origo/origo/core"

	"github.com/go-origo/origo/internal/boot"
	"github.com/go-origo/origo/internal/channel"
)

type testApp struct {
	core.Core[testApp]
	Services[testApp]
}

type item struct {
	ID   int32    `json:"id" grpc:"field=2"`
	Tags []string `json:"tags" grpc:"field=5"`
	Next *item    `json:"next" grpc:"field=8"`
}

type payload struct {
	Active   bool            `json:"active" grpc:"field=1"`
	Count    int8            `json:"count" grpc:"field=2"`
	Size     uint64          `json:"size" grpc:"field=3"`
	Ratio    float32         `json:"ratio" grpc:"field=4"`
	Name     string          `json:"name" grpc:"field=5" validate:"required"`
	Blob     []byte          `json:"blob" grpc:"field=6"`
	Items    []item          `json:"items" grpc:"field=7"`
	ByID     map[int32]*item `json:"by_id" grpc:"field=8"`
	Optional *int64          `json:"optional_value" grpc:"field=9"`
	When     time.Time       `json:"when" grpc:"field=10"`
	Delay    time.Duration   `json:"delay" grpc:"field=11"`
}

type echoInput struct {
	payload
	Token string `grpc:"header=X-Token"`
}

func echo(ctx context.Context, in echoInput) (payload, core.NoErrors) {
	core.SetResponseHeader(ctx, "X-Token", "discarded")
	core.SetResponseHeader(ctx, "X-Token", in.Token)
	core.AddResponseHeader(ctx, "X-Token", "second")
	return in.payload, nil
}

func echoApp(cfg Config) (*testApp, *Server) {
	s := New(cfg)
	app := boot.New(testApp{}, s)
	app.GRPC("demo.v1.Echo").Branch().GRPC("RoundTrip").Command(echo)
	return app, s
}

func connect(t *testing.T, app interface{ Build() error }, s *Server) *grpc.ClientConn {
	t.Helper()
	return connectWithCredentials(t, app, s, insecure.NewCredentials())
}

func connectWithCredentials(t *testing.T, app interface{ Build() error }, s *Server, creds credentials.TransportCredentials, opts ...grpc.DialOption) *grpc.ClientConn {
	t.Helper()
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
	listener := bufconn.Listen(1 << 20)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.ServeListener(ctx, listener) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	opts = append(opts,
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return listener.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(creds),
	)
	cc, err := grpc.NewClient("passthrough:///test", opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	return cc
}

func reflectedMethod(t *testing.T, cc *grpc.ClientConn) protoreflect.MethodDescriptor {
	t.Helper()
	stream, err := reflectionv1.NewServerReflectionClient(cc).ServerReflectionInfo(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer stream.CloseSend()
	if err := stream.Send(&reflectionv1.ServerReflectionRequest{
		MessageRequest: &reflectionv1.ServerReflectionRequest_FileContainingSymbol{FileContainingSymbol: "demo.v1.Echo.RoundTrip"},
	}); err != nil {
		t.Fatal(err)
	}
	response, err := stream.Recv()
	if err != nil {
		t.Fatal(err)
	}
	raw := response.GetFileDescriptorResponse().GetFileDescriptorProto()
	if len(raw) != 3 {
		t.Fatalf("reflection returned %d descriptors, want service and two imports: %v", len(raw), response.GetErrorResponse())
	}
	var fd pb.FileDescriptorProto
	if err := proto.Unmarshal(raw[0], &fd); err != nil {
		t.Fatal(err)
	}
	d, err := protodesc.NewFile(&fd, protoregistry.GlobalFiles)
	if err != nil {
		t.Fatal(err)
	}
	return d.Services().Get(0).Methods().Get(0)
}

func TestUnary(t *testing.T) {
	app, s := echoApp(Config{Reflection: true})
	cc := connect(t, app, s)
	method := reflectedMethod(t, cc)
	const path = "/demo.v1.Echo/RoundTrip"
	for _, tc := range []struct {
		name, input string
		code        codes.Code
		field       string
	}{
		{
			name:  "all types",
			input: `{"active":true,"count":-128,"size":"18446744073709551615","ratio":"NaN","name":"test","blob":"AAEC","items":[{"id":2,"tags":["a"],"next":{"id":3}}],"byId":{"4":{"id":4}},"optionalValue":"0","when":"2026-03-04T10:00:00.123Z","delay":"-0.123s"}`,
		},
		{name: "required", input: `{}`, code: codes.InvalidArgument, field: "name"},
		{name: "overflow", input: `{"name":"test","count":128}`, code: codes.InvalidArgument, field: "count"},
		{name: "duration overflow", input: `{"name":"test","delay":"10000000000s"}`, code: codes.InvalidArgument, field: "delay"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			in, out := dynamicpb.NewMessage(method.Input()), dynamicpb.NewMessage(method.Output())
			if err := protojson.Unmarshal([]byte(tc.input), in); err != nil {
				t.Fatal(err)
			}
			ctx := metadata.AppendToOutgoingContext(t.Context(), "X-TOKEN", "first")
			var headers metadata.MD
			err := cc.Invoke(ctx, path, in, out, grpc.Header(&headers))
			if got := status.Code(err); got != tc.code {
				t.Fatalf("code = %s, want %s: %v", got, tc.code, err)
			}
			if tc.code == codes.OK {
				got, err := protojson.Marshal(out)
				if err != nil {
					t.Fatal(err)
				}
				want, err := protojson.Marshal(in)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(got, want) {
					t.Errorf("response = %s, want %s", got, want)
				}
				if got := headers.Get("x-token"); !reflect.DeepEqual(got, []string{"first", "second"}) {
					t.Errorf("headers = %v", headers)
				}
				return
			}
			details := status.Convert(err).Details()
			if len(details) != 2 {
				t.Fatalf("details = %v", details)
			}
			info, ok := details[1].(*errdetails.ErrorInfo)
			if !ok || info.GetReason() != "invalid_input" || info.GetDomain() != "origo" {
				t.Errorf("details = %v, want invalid_input", details)
			}
			bad, ok := details[0].(*errdetails.BadRequest)
			if !ok || len(bad.FieldViolations) != 1 || bad.FieldViolations[0].Field != tc.field {
				t.Errorf("details = %v, want field %q", details, tc.field)
			}
		})
	}
}

type invalid struct{ core.Invalid[invalid] }
type unauthenticated struct {
	core.Unauthenticated[unauthenticated]
}
type forbidden struct{ core.Forbidden[forbidden] }
type notFound struct{ core.NotFound[notFound] }
type conflict struct{ core.Conflict[conflict] }
type limited struct{ core.Limited[limited] }
type unavailable struct{ core.Unavailable[unavailable] }
type timeout struct{ core.Timeout[timeout] }

// noCredit has a user-defined kind, so gRPC maps its Base.
type noCredit struct{ core.ErrOf[noCredit] }

func (noCredit) Kind() core.ErrKind {
	return core.ErrKind{Name: "payment_required", Base: core.CategoryForbidden, HTTP: 402}
}

func failWith[F core.Failure](failure F) func(context.Context, core.NoInput) (core.NoOutput, core.Err[F]) {
	return func(context.Context, core.NoInput) (core.NoOutput, core.Err[F]) {
		return core.NoOutput{}, failure
	}
}

func TestErrorCodes(t *testing.T) {
	s := New(Config{})
	app := boot.New(testApp{}, s)
	api := app.GRPC("test.Status").Branch()
	api.GRPC("Invalid").Command(failWith(invalid{}))
	api.GRPC("Unauthenticated").Command(failWith(unauthenticated{}))
	api.GRPC("Forbidden").Command(failWith(forbidden{}))
	api.GRPC("NotFound").Command(failWith(notFound{}))
	api.GRPC("Conflict").Command(failWith(conflict{}))
	api.GRPC("Limited").Command(failWith(limited{}))
	api.GRPC("Unavailable").Command(failWith(unavailable{}))
	api.GRPC("Timeout").Command(failWith(timeout{}))
	api.GRPC("Custom").Command(failWith(noCredit{}))
	api.GRPC("Internal").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
		return core.NoOutput{}, errors.New("secret")
	})
	cc := connect(t, app, s)
	for name, want := range map[string]codes.Code{
		"Invalid":         codes.InvalidArgument,
		"Unauthenticated": codes.Unauthenticated,
		"Forbidden":       codes.PermissionDenied,
		"NotFound":        codes.NotFound,
		"Conflict":        codes.AlreadyExists,
		"Limited":         codes.ResourceExhausted,
		"Unavailable":     codes.Unavailable,
		"Timeout":         codes.DeadlineExceeded,
		"Custom":          codes.PermissionDenied,
		"Internal":        codes.Internal,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			err := cc.Invoke(t.Context(), "/test.Status/"+name, &emptypb.Empty{}, &emptypb.Empty{})
			st := status.Convert(err)
			if st.Code() != want || (want == codes.Internal && st.Message() != "internal error") {
				t.Errorf("status = %v, want %s", st, want)
			}
			details := st.Details()
			if len(details) != 1 {
				t.Fatalf("details = %v", details)
			}
			info, ok := details[0].(*errdetails.ErrorInfo)
			if !ok || info.Domain != "origo" || info.Reason == "" {
				t.Errorf("details = %v", details)
			}
		})
	}
}

func registerResponse[O any](app *testApp, address string) {
	app.GRPC(address).Command(func(context.Context, core.NoInput) (O, core.NoErrors) {
		var out O
		return out, nil
	})
}

func TestBuildRejects(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		register   func(*testApp)
	}{
		{"missing service", "Service/Method", registerResponseAt[core.NoOutput]("Get")},
		{"duplicate", "duplicate protobuf field number 2", registerResponseAt[struct {
			A int `json:"a" grpc:"field=2"`
			B int `json:"b" grpc:"field=2"`
		}]("test.Service/Get")},
		{"mix", "mixes tagged and untagged", registerResponseAt[struct {
			A int `json:"a" grpc:"field=3"`
			B int
		}]("test.Service/Get")},
		{"reserved", "protobuf field number", registerResponseAt[struct {
			A int `grpc:"field=19000"`
		}]("test.Service/Get")},
		{"unsupported", "unsupported protobuf type", registerResponseAt[struct {
			A complex128
		}]("test.Service/Get")},
		{"JSON name collision", "share JSON name", registerResponseAt[struct {
			First  int `json:"user_id"`
			Second int `json:"userId"`
		}]("test.Service/Get")},
		{"map entry collision", "protobuf map field", registerResponseAt[struct {
			First  map[string]string `json:"things"`
			Second map[string]string `json:"Things"`
		}]("test.Service/Get")},
		{"custom root output", "custom JSON or text encoding", registerResponseAt[*customStruct]("test.Service/Get")},
		{"custom nested output", "custom JSON or text encoding", registerResponseAt[struct {
			Data *customStruct
		}]("test.Service/Get")},
		{"opaque struct", "opaque struct", registerResponseAt[struct {
			Data *sync.Mutex
		}]("test.Service/Get")},
		{"custom collection", "custom JSON or text encoding", registerResponseAt[customSlice]("test.Service/Get")},
		{"unsupported recursive slice", "unsupported protobuf collection element", registerResponseAt[recursiveSlice]("test.Service/Get")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := boot.New(testApp{}, New(Config{}))
			tc.register(app)
			if err := app.Build(); err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "grpc_test.go:") {
				t.Errorf("Build = %v, want file:line and %q", err, tc.want)
			}
		})
	}
}

type recursiveSlice []recursiveSlice

func registerResponseAt[O any](address string) func(*testApp) {
	return func(app *testApp) { registerResponse[O](app, address) }
}

func TestProtoGolden(t *testing.T) {
	app, _ := echoApp(Config{})
	registerResponse[core.NoOutput](app, "demo.v1.Echo/Ping")
	got, err := Proto(app)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join("testdata", "echo.proto")
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("Proto() =\n%s\nwant:\n%s", got, want)
	}
	got[0] = 0
	again, err := Proto(app)
	if err != nil || !bytes.Equal(again, want) {
		t.Fatalf("Proto() after editing the returned bytes = %s, %v", again, err)
	}
}

func TestProtoFiles(t *testing.T) {
	app := boot.New(testApp{}, New(Config{}))
	registerResponse[core.NoOutput](app, "second.Service/Ping")
	registerResponse[core.NoOutput](app, "first.Service/Ping")
	files, err := ProtoFiles(app)
	if err != nil || len(files) != 2 || !bytes.Contains(files["first/api.proto"], []byte("package first;")) {
		t.Fatalf("ProtoFiles() = %v, %v", files, err)
	}
	if _, err := Proto(app); err == nil {
		t.Fatal("Proto() accepted multiple protobuf packages")
	}
}

func TestMessageLimit(t *testing.T) {
	s := New(Config{MaxRecvMsgSize: 10})
	app := boot.New(testApp{}, s)
	app.GRPC("Service/Check").Command(func(_ context.Context, in struct {
		Value string `json:"value"`
	}) (string, core.NoErrors) {
		return in.Value, nil
	})
	cc := connect(t, app, s)
	for _, text := range []string{"too long for limit", "short"} {
		var out wrapperspb.StringValue
		err := cc.Invoke(t.Context(), "/Service/Check", wrapperspb.String(text), &out)
		if len(text) > 10 {
			if status.Code(err) != codes.ResourceExhausted {
				t.Errorf("got %v, want ResourceExhausted", err)
			}
		} else if err != nil || out.Value != text {
			t.Errorf("response = %q, %v", out.Value, err)
		}
	}
}

func FuzzConversion(f *testing.F) {
	f.Add("sample", []byte{0, 1}, int64(7), float64(0.25), true)
	f.Add("", []byte{}, int64(math.MinInt64), float64(math.Inf(1)), false)
	app := boot.New(testApp{}, New(Config{}))
	cmd := app.GRPC("Service/Convert").Command(func(context.Context, core.NoInput) (payload, core.NoErrors) {
		return payload{}, nil
	})
	if err := app.Build(); err != nil {
		f.Fatal(err)
	}
	m, _, err := compileMethod(cmd.Info())
	if err != nil {
		f.Fatal(err)
	}
	file := newFile("")
	file.services["Service"] = []*method{m}
	if _, err := file.build(descriptorResolver{files: new(protoregistry.Files)}); err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, name string, blob []byte, n int64, ratio float64, active bool) {
		if !utf8.ValidString(name) || len(blob) > 4096 || len(name) > 4096 {
			t.Skip()
		}
		want := payload{
			Active: active, Count: int8(n), Size: uint64(n), Ratio: float32(ratio), Name: name, Blob: blob,
			Items:    []item{{ID: int32(n), Next: &item{Tags: []string{name}}}},
			ByID:     map[int32]*item{0: {ID: int32(n)}},
			Optional: &n, When: time.Unix(n%1000000, 123).UTC(), Delay: time.Duration(n),
		}
		msg := dynamicpb.NewMessage(m.response)
		if err := encodeMessage(msg, m.output, reflect.ValueOf(want), 0); err != nil {
			t.Fatal(err)
		}
		wire, err := proto.Marshal(msg)
		if err != nil {
			t.Fatal(err)
		}
		gotMessage := dynamicpb.NewMessage(m.response)
		if err := proto.Unmarshal(wire, gotMessage); err != nil {
			t.Fatal(err)
		}
		var got payload
		if err := decodeMessage(reflect.ValueOf(&got).Elem(), gotMessage, m.output, 0, false); err != nil {
			t.Fatal(err)
		}
		if math.Float32bits(got.Ratio) != math.Float32bits(want.Ratio) && !(got.Ratio == 0 && want.Ratio == 0) {
			t.Fatalf("ratio = %v, want %v", got.Ratio, want.Ratio)
		}
		got.Ratio, want.Ratio = 0, 0
		if len(want.Blob) == 0 {
			want.Blob = nil
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("round trip = %#v, want %#v", got, want)
		}
	})
}

type cliOnly struct{ name string }

func (c cliOnly) Name() string                        { return c.name }
func (cliOnly) Attach(channel.Key, *core.Built) error { return nil }

func TestIgnoresCommandsWithoutGRPCAddress(t *testing.T) {
	app := boot.New(testApp{}, New(Config{}), cliOnly{"cli"})
	app.GRPC("demo.v1.Echo/RoundTrip").Command(echo)
	app.CLI("other").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, nil })
	if err := app.Build(); err != nil {
		t.Fatal(err)
	}
}

type customStruct struct {
	Value string
}

func (*customStruct) UnmarshalText([]byte) error { return nil }

type customSlice []int

func (customSlice) MarshalJSON() ([]byte, error) { return []byte(`[]`), nil }

func TestCollidingRPCMessages(t *testing.T) {
	app := boot.New(testApp{}, New(Config{}))
	f := func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) { return core.NoOutput{}, nil }
	a := app.GRPC("test.User_Admin/Get").Command(f)
	b := app.GRPC("test.User/Admin_Get").Command(f)
	err := app.Build()
	if err == nil || !strings.Contains(err.Error(), a.Info().At) || !strings.Contains(err.Error(), b.Info().At) ||
		!strings.Contains(err.Error(), "same protobuf message") {
		t.Fatalf("Build = %v", err)
	}
}

func TestNoCommands(t *testing.T) {
	app := boot.New(testApp{}, New(Config{}))
	if data, err := Proto(app); err == nil || err.Error() != "grpc: no gRPC commands registered" || data != nil {
		t.Fatalf("Proto = %q, %v", data, err)
	}
	if files, err := ProtoFiles(app); err != nil || len(files) != 0 {
		t.Fatalf("ProtoFiles = %v, %v", files, err)
	}
}

func TestAttachTwice(t *testing.T) {
	s := New(Config{})
	if err := boot.New(testApp{}, s).Build(); err != nil {
		t.Fatal(err)
	}
	if err := boot.New(testApp{}, s).Build(); err == nil || !strings.Contains(err.Error(), "already attached") {
		t.Fatalf("second Build = %v", err)
	}
}

type orderConflict struct {
	core.Conflict[orderConflict]
	Name string `json:"name"`
	IDs  []int  `json:"ids"`
}

func TestResponseMetadataAndErrorInfo(t *testing.T) {
	interceptor := func(ctx context.Context, req any, info *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		if strings.HasSuffix(info.FullMethod, "/NoHeaderStream") {
			ctx = grpc.NewContextWithServerTransportStream(ctx, nil)
		}
		return next(ctx, req)
	}
	s := New(Config{ServerOptions: []grpc.ServerOption{grpc.UnaryInterceptor(interceptor)}})
	app := boot.New(testApp{}, s)
	api := app.GRPC("test.Service").Branch()
	f := func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.Err[orderConflict]) {
		core.SetResponseHeader(ctx, "X-ID", "good")
		core.AddResponseHeader(ctx, "X-ID", "bad	value")
		core.SetResponseHeader(ctx, "X!Invalid", "ignored")
		core.SetResponseHeader(ctx, "X-Plain", "café")
		core.SetResponseHeader(ctx, "X-Binary-Bin", "café")
		return core.NoOutput{}, orderConflict{Name: "ada", IDs: []int{1, 2}}
	}
	api.GRPC("Metadata").Command(f)
	api.GRPC("NoHeaderStream").Command(f)
	cc := connect(t, app, s)
	for _, method := range []string{"Metadata", "NoHeaderStream"} {
		t.Run(method, func(t *testing.T) {
			var headers metadata.MD
			err := cc.Invoke(t.Context(), "/test.Service/"+method, &emptypb.Empty{}, &emptypb.Empty{}, grpc.Header(&headers))
			st := status.Convert(err)
			if st.Code() != codes.AlreadyExists || len(st.Details()) != 1 {
				t.Fatalf("status = %v", st)
			}
			info, ok := st.Details()[0].(*errdetails.ErrorInfo)
			if !ok || info.GetReason() != "order_conflict" || info.GetDomain() != "origo" ||
				!reflect.DeepEqual(info.GetMetadata(), map[string]string{"name": "ada", "ids": "[1,2]"}) {
				t.Errorf("details = %v", st.Details())
			}
			if method == "Metadata" && (!reflect.DeepEqual(headers.Get("x-id"), []string{"good"}) ||
				len(headers.Get("x!invalid")) != 0 || len(headers.Get("x-plain")) != 0 ||
				!reflect.DeepEqual(headers.Get("x-binary-bin"), []string{"café"})) {
				t.Errorf("headers = %v", headers)
			}
		})
	}
}
