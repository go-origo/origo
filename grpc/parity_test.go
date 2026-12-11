package grpc

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/dynamicpb"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/go-origo/origo/core"

	"github.com/go-origo/origo/internal/boot"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/web"
)

type parityOutput struct {
	Name  string        `json:"name" validate:"required"`
	When  time.Time     `json:"when"`
	Delay time.Duration `json:"delay"`
}

type parityInput struct {
	parityOutput
	Token string `http:"header=X-Token" grpc:"header=x-token"`
}

type parityFailure struct {
	method, code string
	category     core.Category
	httpStatus   int
	rpcCode      codes.Code
	command      *core.Command[core.NoInput, core.NoOutput]
	want         error
}

func registerParityFailure[F core.Failure](app *testApp, method, code string, category core.Category, httpStatus int, rpcCode codes.Code, want F) parityFailure {
	cmd := app.HTTP("GET /" + method).GRPC("test.Status/" + method).Command(failWith(want))
	return parityFailure{method, code, category, httpStatus, rpcCode, cmd, want}
}

func TestChannelParity(t *testing.T) {
	s := New(Config{Reflection: true})
	app := boot.New(testApp{}, s, web.New(web.Config{}))
	echo := app.HTTP("POST /echo").GRPC("demo.v1.Echo/RoundTrip").Command(func(_ context.Context, in parityInput) (parityOutput, core.NoErrors) {
		out := in.parityOutput
		out.Name += in.Token
		return out, nil
	})
	failures := []parityFailure{
		registerParityFailure(app, "Invalid", "invalid", core.CategoryInvalid, 400, codes.InvalidArgument, invalid{}),
		registerParityFailure(app, "Unauthenticated", "unauthenticated", core.CategoryUnauthenticated, 401, codes.Unauthenticated, unauthenticated{}),
		registerParityFailure(app, "Forbidden", "forbidden", core.CategoryForbidden, 403, codes.PermissionDenied, forbidden{}),
		registerParityFailure(app, "NotFound", "not_found", core.CategoryNotFound, 404, codes.NotFound, notFound{}),
		registerParityFailure(app, "Conflict", "conflict", core.CategoryConflict, 409, codes.AlreadyExists, conflict{}),
		registerParityFailure(app, "Limited", "limited", core.CategoryLimited, 429, codes.ResourceExhausted, limited{}),
		registerParityFailure(app, "Unavailable", "unavailable", core.CategoryUnavailable, 503, codes.Unavailable, unavailable{}),
		registerParityFailure(app, "Timeout", "timeout", core.CategoryTimeout, 504, codes.DeadlineExceeded, timeout{}),
	}
	internal := app.HTTP("GET /Internal").GRPC("test.Status/Internal").Command(func(context.Context, core.NoInput) (core.NoOutput, core.NoErrors) {
		return core.NoOutput{}, core.Internal
	})
	failures = append(failures, parityFailure{"Internal", "internal", core.CategoryInternal, 500, codes.Internal, internal, core.Internal})
	cc := connect(t, app, s)
	handler, err := web.Handler(app)
	if err != nil {
		t.Fatal(err)
	}
	method := reflectedMethod(t, cc)

	for _, tc := range failures {
		t.Run(tc.method, func(t *testing.T) {
			_, callErr := tc.command.Call(t.Context(), core.NoInput{})
			if !errors.Is(callErr, tc.want) {
				t.Fatalf("Call error = %v, want %v", callErr, tc.want)
			}
			if tc.category != core.CategoryInternal {
				view, _ := tc.command.Info().For("")
				if len(view.Errors) != 1 || view.Errors[0].Category != tc.category || view.Errors[0].Code != tc.code {
					t.Fatalf("Call failure declaration = %+v", view.Errors)
				}
			}
			rpcErr := cc.Invoke(t.Context(), "/test.Status/"+tc.method, &emptypb.Empty{}, &emptypb.Empty{})
			if st := status.Convert(rpcErr); st.Code() != tc.rpcCode || st.Message() != callErr.Error() {
				t.Errorf("gRPC status = %v, want %s and %q", st, tc.rpcCode, callErr)
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/"+tc.method, nil))
			problem := readProblem(t, w)
			if w.Code != tc.httpStatus || problem.Code != tc.code || problem.Detail != callErr.Error() {
				t.Errorf("HTTP response = %d %s", w.Code, w.Body)
			}
		})
	}

	when := time.Date(2026, 3, 4, 10, 0, 0, 123000000, time.UTC)
	for _, tc := range []struct {
		name, input string
		value       parityOutput
		token       string
	}{
		{name: "success", input: `{"name":"echo","when":"2026-03-04T10:00:00.123Z","delay":"1.25s"}`, value: parityOutput{"echo", when, 1250 * time.Millisecond}},
		{name: "metadata", input: `{"name":"echo","when":"2026-03-04T10:00:00.123Z","delay":"1.25s"}`, value: parityOutput{"echo", when, 1250 * time.Millisecond}, token: "-token"},
		{name: "validation", input: `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			callOut, callErr := echo.Call(t.Context(), parityInput{parityOutput: tc.value, Token: tc.token})
			req := httptest.NewRequest(http.MethodPost, "/echo", strings.NewReader(tc.input))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Token", tc.token)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			in, out := dynamicpb.NewMessage(method.Input()), dynamicpb.NewMessage(method.Output())
			if err := protojson.Unmarshal([]byte(tc.input), in); err != nil {
				t.Fatal(err)
			}
			ctx := metadata.AppendToOutgoingContext(t.Context(), "x-token", tc.token)
			rpcErr := cc.Invoke(ctx, "/demo.v1.Echo/RoundTrip", in, out)
			if tc.name == "validation" {
				e, ok := errors.AsType[*core.Error](callErr)
				if !ok || e.Category != core.CategoryInvalid || e.Code != "invalid_input" || len(e.Fields) != 1 || e.Fields[0].Field != "name" {
					t.Fatalf("Call validation = %v", callErr)
				}
				problem := readProblem(t, w)
				if w.Code != http.StatusBadRequest || problem.Code != e.Code || !reflect.DeepEqual(problem.Errors, e.Fields) {
					t.Errorf("HTTP validation = %d %s", w.Code, w.Body)
				}
				st := status.Convert(rpcErr)
				details := st.Details()
				if st.Code() != codes.InvalidArgument || len(details) != 2 {
					t.Fatalf("gRPC validation = %v", st)
				}
				bad, ok := details[0].(*errdetails.BadRequest)
				if !ok || len(bad.FieldViolations) != 1 || bad.FieldViolations[0].Field != e.Fields[0].Field || bad.FieldViolations[0].Description != e.Fields[0].Message {
					t.Errorf("gRPC validation details = %v", details)
				}
				return
			}
			want := tc.value
			want.Name += tc.token
			if callErr != nil || callOut != want {
				t.Fatalf("Call = %+v, %v, want %+v", callOut, callErr, want)
			}
			var httpOut parityOutput
			if err := channel.UnmarshalJSON(w.Body.Bytes(), &httpOut); err != nil || w.Code != http.StatusOK || httpOut != callOut {
				t.Errorf("HTTP = %d %s, decode error = %v", w.Code, w.Body, err)
			}
			expected := dynamicpb.NewMessage(method.Output())
			if err := protojson.Unmarshal(w.Body.Bytes(), expected); err != nil {
				t.Fatal(err)
			}
			if rpcErr != nil || !proto.Equal(out, expected) {
				t.Errorf("gRPC = %v, %v, want %v", out, rpcErr, expected)
			}
		})
	}
}

type parityProblem struct {
	Code   string            `json:"code"`
	Detail string            `json:"detail"`
	Errors []core.FieldError `json:"errors"`
}

func readProblem(t *testing.T, w *httptest.ResponseRecorder) parityProblem {
	t.Helper()
	var p parityProblem
	if err := channel.UnmarshalJSON(w.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	return p
}
