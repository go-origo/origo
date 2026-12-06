// Command huma serves the benchmark HTTP contract on danielgtaylor/huma/v2 + chi/v5.
package main

import (
	"context"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"

	"github.com/origo-go/origo/bench/competitors/internal/benchsrv"
)

type humaDuration struct{ benchsrv.Duration }

func (humaDuration) Schema(_ huma.Registry) *huma.Schema {
	return &huma.Schema{Type: huma.TypeString, Format: "duration"}
}

type pingOut struct {
	Body bool
}

type jobGetIn struct {
	ID    string `path:"id"`
	Limit int    `query:"limit"`
}

type jobPageOut struct {
	Body benchsrv.JobPage
}

type jobCreateBody struct {
	Name     string       `json:"name" minLength:"3" maxLength:"64"`
	Delay    humaDuration `json:"delay"`
	Priority int          `json:"priority" minimum:"1" maximum:"5"`
}

type jobCreateIn struct {
	Body jobCreateBody
}

func (in *jobCreateIn) Resolve(_ huma.Context) []error {
	d := time.Duration(in.Body.Delay.Duration)
	if d < 10*time.Millisecond || d > time.Minute {
		return []error{&huma.ErrorDetail{
			Location: "body.delay",
			Message:  "delay must be between 10ms and 1m",
			Value:    d.String(),
		}}
	}
	return nil
}

type jobCreateOut struct {
	Body jobCreateBody
}

type jobMissingIn struct {
	ID string `path:"id"`
}

type humaJobMissingError struct {
	Type   string `json:"type"`
	Title  string `json:"title"`
	Status int    `json:"status"`
	Code   string `json:"code"`
	ID     string `json:"id"`
}

func (e *humaJobMissingError) Error() string               { return "job missing: " + e.ID }
func (e *humaJobMissingError) GetStatus() int              { return http.StatusNotFound }
func (e *humaJobMissingError) ContentType(_ string) string { return "application/problem+json" }

type largeEchoIn struct {
	Body benchsrv.LargePayload
}

type largeEchoOut struct {
	Body benchsrv.LargePayload
}

type listIn struct {
	N int `query:"n" minimum:"1" maximum:"1000"`
}

type listOut struct {
	Body []benchsrv.Item
}

type mwIn struct {
	ID string `path:"id"`
}

type mwOut struct {
	Body benchsrv.MiddlewareResult
}

func countDepth(ctx huma.Context, next func(huma.Context)) {
	depth := benchsrv.DepthFromContext(ctx.Context())
	next(huma.WithValue(ctx, benchsrv.DepthKey{}, depth+1))
}

func newHandler() http.Handler {
	router := chi.NewMux()
	api := humachi.New(router, huma.DefaultConfig("huma-bench", "1.0.0"))

	huma.Register(api, huma.Operation{
		OperationID: "ping",
		Method:      http.MethodGet,
		Path:        "/ping",
	}, func(_ context.Context, _ *struct{}) (*pingOut, error) {
		return &pingOut{Body: true}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "get-job",
		Method:      http.MethodGet,
		Path:        "/jobs/{id}",
	}, func(_ context.Context, in *jobGetIn) (*jobPageOut, error) {
		return &jobPageOut{Body: benchsrv.JobPage{ID: in.ID, Limit: in.Limit}}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "create-job",
		Method:      http.MethodPost,
		Path:        "/jobs",
	}, func(_ context.Context, in *jobCreateIn) (*jobCreateOut, error) {
		return &jobCreateOut{Body: in.Body}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "job-error",
		Method:      http.MethodGet,
		Path:        "/errors/{id}",
	}, func(_ context.Context, in *jobMissingIn) (*struct{}, error) {
		return nil, &humaJobMissingError{
			Type:   "about:blank",
			Title:  "Not Found",
			Status: http.StatusNotFound,
			Code:   "job_missing",
			ID:     in.ID,
		}
	})

	huma.Register(api, huma.Operation{
		OperationID: "echo-large",
		Method:      http.MethodPost,
		Path:        "/echo/large",
	}, func(_ context.Context, in *largeEchoIn) (*largeEchoOut, error) {
		return &largeEchoOut{Body: in.Body}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "list-items",
		Method:      http.MethodGet,
		Path:        "/list",
	}, func(_ context.Context, in *listIn) (*listOut, error) {
		return &listOut{Body: benchsrv.MakeItems(in.N)}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "middleware-chain",
		Method:      http.MethodGet,
		Path:        "/mw/{id}",
		Middlewares: huma.Middlewares{countDepth, countDepth, countDepth, countDepth, countDepth},
	}, func(ctx context.Context, in *mwIn) (*mwOut, error) {
		return &mwOut{Body: benchsrv.MiddlewareResult{
			Job:   strings.ToUpper(in.ID),
			Depth: benchsrv.DepthFromContext(ctx),
		}}, nil
	})

	return router
}

func main() {
	flags := benchsrv.ParseFlags()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := benchsrv.ServeHTTP(ctx, flags, newHandler()); err != nil {
		_, _ = os.Stderr.WriteString("huma server: " + err.Error() + "\n")
		os.Exit(1)
	}
}
