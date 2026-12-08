// Command chi serves the benchmark HTTP contract on go-chi/chi/v5.
package main

import (
	"context"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/go-chi/chi/v5"

	"github.com/go-origo/origo/bench/competitors/internal/benchsrv"
)

func countDepth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		depth := benchsrv.DepthFromContext(r.Context())
		next.ServeHTTP(w, r.WithContext(benchsrv.ContextWithDepth(r.Context(), depth+1)))
	})
}

func newHandler() http.Handler {
	r := chi.NewRouter()
	r.Get("/ping", func(w http.ResponseWriter, _ *http.Request) {
		benchsrv.WriteJSONPlain(w, http.StatusOK, true)
	})
	r.Get("/jobs/{id}", func(w http.ResponseWriter, req *http.Request) {
		limit, err := benchsrv.ParseQueryInt(req.URL.Query().Get("limit"))
		if err != nil {
			benchsrv.WriteProblem(w, http.StatusBadRequest, map[string]string{"error": "invalid limit"})
			return
		}
		benchsrv.WriteJSONPlain(w, http.StatusOK, benchsrv.JobPage{ID: chi.URLParam(req, "id"), Limit: limit})
	})
	r.Post("/jobs", func(w http.ResponseWriter, req *http.Request) {
		body, release, status, err := benchsrv.ReadJSONBody(w, req, 1<<20)
		if err != nil {
			benchsrv.WriteProblem(w, status, map[string]string{"error": err.Error()})
			return
		}
		defer release()
		var in benchsrv.JobCreateStd
		if err := benchsrv.UnmarshalJSONStrict(body, &in); err != nil {
			benchsrv.WriteProblem(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if err := benchsrv.ValidateJobCreate(in.Name, in.Delay, in.Priority); err != nil {
			benchsrv.WriteProblem(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		benchsrv.WriteJSON(w, http.StatusOK, in)
	})
	r.Get("/errors/{id}", func(w http.ResponseWriter, req *http.Request) {
		benchsrv.WriteProblem(w, http.StatusNotFound, benchsrv.NewJobMissingProblem(chi.URLParam(req, "id")))
	})
	r.Post("/echo/large", func(w http.ResponseWriter, req *http.Request) {
		body, release, status, err := benchsrv.ReadJSONBody(w, req, 8<<20)
		if err != nil {
			benchsrv.WriteProblem(w, status, map[string]string{"error": err.Error()})
			return
		}
		defer release()
		var in benchsrv.LargePayload
		if err := benchsrv.UnmarshalJSONStrictPlain(body, &in); err != nil {
			benchsrv.WriteProblem(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		benchsrv.WriteJSONPlain(w, http.StatusOK, in)
	})
	r.Get("/list", func(w http.ResponseWriter, req *http.Request) {
		n, err := benchsrv.ParseQueryInt(req.URL.Query().Get("n"))
		if err != nil {
			benchsrv.WriteProblem(w, http.StatusBadRequest, map[string]string{"error": "invalid n"})
			return
		}
		if err := benchsrv.ValidateListN(n); err != nil {
			benchsrv.WriteProblem(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
			return
		}
		benchsrv.WriteJSONPlain(w, http.StatusOK, benchsrv.MakeItems(n))
	})
	r.With(countDepth, countDepth, countDepth, countDepth, countDepth).Get("/mw/{id}", func(w http.ResponseWriter, req *http.Request) {
		benchsrv.WriteJSONPlain(w, http.StatusOK, benchsrv.MiddlewareResult{
			Job:   strings.ToUpper(chi.URLParam(req, "id")),
			Depth: benchsrv.DepthFromContext(req.Context()),
		})
	})
	return r
}

func main() {
	flags := benchsrv.ParseFlags()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := benchsrv.ServeHTTP(ctx, flags, newHandler()); err != nil {
		_, _ = os.Stderr.WriteString("chi server: " + err.Error() + "\n")
		os.Exit(1)
	}
}
