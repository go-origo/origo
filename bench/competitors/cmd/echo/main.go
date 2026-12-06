// Command echo serves the benchmark HTTP contract on labstack/echo/v5.
package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/labstack/echo/v5"

	"github.com/origo-go/origo/bench/competitors/internal/benchsrv"
)

func countDepth(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		depth, _ := c.Get("depth").(int)
		c.Set("depth", depth+1)
		return next(c)
	}
}

func newHandler(quiet bool) http.Handler {
	e := echo.New()
	if quiet {
		e.Logger = slog.New(slog.DiscardHandler)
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
		var in benchsrv.JobCreateIn
		if err := c.Bind(&in); err != nil {
			return c.JSON(http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		if err := benchsrv.ValidateJobCreate(in.Name, time.Duration(in.Delay), in.Priority); err != nil {
			return c.JSON(http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		}
		return c.JSON(http.StatusOK, in)
	})
	e.GET("/errors/:id", func(c *echo.Context) error {
		body, _ := json.Marshal(benchsrv.NewJobMissingProblem(c.Param("id")))
		return c.Blob(http.StatusNotFound, "application/problem+json", body)
	})
	e.POST("/echo/large", func(c *echo.Context) error {
		var in benchsrv.LargePayload
		if err := c.Bind(&in); err != nil {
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
		depth, _ := c.Get("depth").(int)
		return c.JSON(http.StatusOK, benchsrv.MiddlewareResult{
			Job:   strings.ToUpper(c.Param("id")),
			Depth: depth,
		})
	}, countDepth, countDepth, countDepth, countDepth, countDepth)
	_ = io.Discard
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
