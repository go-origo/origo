// Command echo serves the benchmark HTTP contract on labstack/echo/v5.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/labstack/echo/v5"

	"github.com/go-origo/origo/bench/competitors/internal/benchsrv"
)

type jobMissingErr struct {
	ID string
}

func (e *jobMissingErr) Error() string { return "job missing: " + e.ID }

func countDepth(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		ctx := c.Request().Context()
		c.SetRequest(c.Request().WithContext(benchsrv.ContextWithDepth(ctx, benchsrv.DepthFromContext(ctx)+1)))
		return next(c)
	}
}

func newHandler(quiet bool) http.Handler {
	e := echo.New()
	if quiet {
		e.Logger = slog.New(slog.DiscardHandler)
	}
	defaultErrHandler := echo.DefaultHTTPErrorHandler(false)
	e.HTTPErrorHandler = func(c *echo.Context, err error) {
		if missing, ok := errors.AsType[*jobMissingErr](err); ok {
			body, _ := json.Marshal(benchsrv.NewJobMissingProblem(missing.ID))
			_ = c.Blob(http.StatusNotFound, "application/problem+json", body)
			return
		}
		defaultErrHandler(c, err)
	}
	e.GET("/ping", func(c *echo.Context) error {
		return c.JSON(http.StatusOK, true)
	})
	e.GET("/jobs/:id", func(c *echo.Context) error {
		limit, err := benchsrv.ParseQueryInt(c.QueryParam("limit"))
		if err != nil {
			return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid limit"})
		}
		return c.JSON(http.StatusOK, benchsrv.JobPage{ID: c.Param("id"), Limit: limit})
	})
	e.POST("/jobs", func(c *echo.Context) error {
		body, release, status, err := benchsrv.ReadJSONBody(c.Response(), c.Request(), 1<<20)
		if err != nil {
			return c.JSON(status, map[string]string{"error": err.Error()})
		}
		defer release()
		var in benchsrv.JobCreateIn
		if err := benchsrv.DecodeJSONStrictV1(body, &in); err != nil {
			return c.JSON(http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		if err := benchsrv.ValidateJobCreate(in.Name, time.Duration(in.Delay), in.Priority); err != nil {
			return c.JSON(http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		}
		return c.JSON(http.StatusOK, in)
	})
	e.GET("/errors/:id", func(c *echo.Context) error {
		return &jobMissingErr{ID: c.Param("id")}
	})
	e.POST("/echo/large", func(c *echo.Context) error {
		body, release, status, err := benchsrv.ReadJSONBody(c.Response(), c.Request(), 8<<20)
		if err != nil {
			return c.JSON(status, map[string]string{"error": err.Error()})
		}
		defer release()
		var in benchsrv.LargePayload
		if err := benchsrv.DecodeJSONStrictV1(body, &in); err != nil {
			return c.JSON(http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		return c.JSON(http.StatusOK, in)
	})
	e.GET("/list", func(c *echo.Context) error {
		n, err := benchsrv.ParseQueryInt(c.QueryParam("n"))
		if err != nil {
			return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid n"})
		}
		if err := benchsrv.ValidateListN(n); err != nil {
			return c.JSON(http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		}
		return c.JSON(http.StatusOK, benchsrv.MakeItems(n))
	})
	e.GET("/mw/:id", func(c *echo.Context) error {
		return c.JSON(http.StatusOK, benchsrv.MiddlewareResult{
			Job:   strings.ToUpper(c.Param("id")),
			Depth: benchsrv.DepthFromContext(c.Request().Context()),
		})
	}, countDepth, countDepth, countDepth, countDepth, countDepth)
	return e
}

func main() {
	flags := benchsrv.ParseFlags()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := benchsrv.ServeHTTP(ctx, flags, newHandler(flags.Quiet)); err != nil {
		_, _ = os.Stderr.WriteString("echo server: " + err.Error() + "\n")
		os.Exit(1)
	}
}
