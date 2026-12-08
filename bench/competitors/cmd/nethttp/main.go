// Command nethttp serves the benchmark HTTP contract on Go stdlib net/http.
package main

import (
	"context"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/go-origo/origo/bench/competitors/internal/benchsrv"
)

func countDepth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		depth := benchsrv.DepthFromContext(r.Context())
		next.ServeHTTP(w, r.WithContext(benchsrv.ContextWithDepth(r.Context(), depth+1)))
	})
}

func newHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ping", func(w http.ResponseWriter, _ *http.Request) {
		benchsrv.WriteJSONPlain(w, http.StatusOK, true)
	})
	mux.HandleFunc("GET /jobs/{id}", func(w http.ResponseWriter, r *http.Request) {
		limit, err := benchsrv.ParseQueryInt(r.URL.Query().Get("limit"))
		if err != nil {
			benchsrv.WriteProblem(w, http.StatusBadRequest, map[string]string{"error": "invalid limit"})
			return
		}
		benchsrv.WriteJSONPlain(w, http.StatusOK, benchsrv.JobPage{ID: r.PathValue("id"), Limit: limit})
	})
	mux.HandleFunc("POST /jobs", func(w http.ResponseWriter, r *http.Request) {
		body, release, status, err := benchsrv.ReadJSONBody(w, r, 1<<20)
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
	mux.HandleFunc("GET /errors/{id}", func(w http.ResponseWriter, r *http.Request) {
		benchsrv.WriteProblem(w, http.StatusNotFound, benchsrv.NewJobMissingProblem(r.PathValue("id")))
	})
	mux.HandleFunc("POST /echo/large", func(w http.ResponseWriter, r *http.Request) {
		body, release, status, err := benchsrv.ReadJSONBody(w, r, 8<<20)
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
	mux.HandleFunc("GET /list", func(w http.ResponseWriter, r *http.Request) {
		n, err := benchsrv.ParseQueryInt(r.URL.Query().Get("n"))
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

	mwHandler := countDepth(countDepth(countDepth(countDepth(countDepth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		benchsrv.WriteJSONPlain(w, http.StatusOK, benchsrv.MiddlewareResult{
			Job:   strings.ToUpper(r.PathValue("id")),
			Depth: benchsrv.DepthFromContext(r.Context()),
		})
	}))))))
	mux.Handle("GET /mw/{id}", mwHandler)
	return mux
}

func main() {
	flags := benchsrv.ParseFlags()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := benchsrv.ServeHTTP(ctx, flags, newHandler()); err != nil {
		_, _ = os.Stderr.WriteString("nethttp server: " + err.Error() + "\n")
		os.Exit(1)
	}
}
