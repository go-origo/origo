// Command rivaas serves the benchmark HTTP contract on rivaas.dev/app
// (rivaas.dev/router + rivaas.dev/binding + rivaas.dev/validation).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"rivaas.dev/app"
	"rivaas.dev/validation"

	"github.com/go-origo/origo/bench/competitors/internal/benchsrv"
)

type jobGetIn struct {
	ID    string `path:"id"`
	Limit int    `query:"limit"`
}

type jobCreateIn struct {
	Name     string            `json:"name" validate:"min=3,max=64"`
	Delay    benchsrv.Duration `json:"delay"`
	Priority int               `json:"priority" validate:"min=1,max=5"`
}

type listIn struct {
	N int `query:"n" validate:"min=1,max=1000"`
}

// failBind keeps validation failures on Rivaas' formatter (422) and maps
// decode/conversion errors to 400; Fail alone reports them as 500.
func failBind(c *app.Context, err error) {
	if _, ok := errors.AsType[*validation.Error](err); ok {
		c.Fail(err)
		return
	}
	c.FailStatus(http.StatusBadRequest, err)
}

func countDepth(c *app.Context) {
	ctx := c.Request.Context()
	c.Request = c.Request.WithContext(benchsrv.ContextWithDepth(ctx, benchsrv.DepthFromContext(ctx)+1))
	c.Next()
}

var errDelayRange = errors.New("delay must be between 10ms and 1m")

func newHandler() (http.Handler, error) {
	a, err := app.New(
		app.WithServiceName("rivaas-bench"),
		app.WithServiceVersion("1.0.0"),
		app.WithoutDefaultMiddleware(),
	)
	if err != nil {
		return nil, err
	}

	a.GET("/ping", func(c *app.Context) {
		_ = c.JSON(http.StatusOK, true)
	})
	a.GET("/jobs/:id", func(c *app.Context) {
		var in jobGetIn
		if err := c.Bind(&in); err != nil {
			failBind(c, err)
			return
		}
		_ = c.JSON(http.StatusOK, benchsrv.JobPage{ID: in.ID, Limit: in.Limit})
	})
	a.POST("/jobs", func(c *app.Context) {
		body, release, status, err := benchsrv.ReadJSONBody(c.Response, c.Request, 1<<20)
		if err != nil {
			c.FailStatus(status, err)
			return
		}
		defer release()
		var in jobCreateIn
		if err := benchsrv.DecodeJSONStrictV1(body, &in); err != nil {
			c.FailStatus(http.StatusBadRequest, err)
			return
		}
		if err := c.Validate(&in); err != nil {
			failBind(c, err)
			return
		}
		if d := time.Duration(in.Delay); d < 10*time.Millisecond || d > time.Minute {
			c.FailStatus(http.StatusUnprocessableEntity, errDelayRange)
			return
		}
		_ = c.JSON(http.StatusOK, in)
	})
	a.GET("/errors/:id", func(c *app.Context) {
		body, _ := json.Marshal(benchsrv.NewJobMissingProblem(c.Param("id")))
		_ = c.Data(http.StatusNotFound, "application/problem+json", body)
	})
	a.POST("/echo/large", func(c *app.Context) {
		body, release, status, err := benchsrv.ReadJSONBody(c.Response, c.Request, 8<<20)
		if err != nil {
			c.FailStatus(status, err)
			return
		}
		defer release()
		var in benchsrv.LargePayload
		if err := benchsrv.DecodeJSONStrictV1(body, &in); err != nil {
			c.FailStatus(http.StatusBadRequest, err)
			return
		}
		_ = c.JSON(http.StatusOK, in)
	})
	a.GET("/list", func(c *app.Context) {
		var in listIn
		if err := c.Bind(&in); err != nil {
			failBind(c, err)
			return
		}
		_ = c.JSON(http.StatusOK, benchsrv.MakeItems(in.N))
	})
	a.GET("/mw/:id", func(c *app.Context) {
		_ = c.JSON(http.StatusOK, benchsrv.MiddlewareResult{
			Job:   strings.ToUpper(c.Param("id")),
			Depth: benchsrv.DepthFromContext(c.Request.Context()),
		})
	}, app.WithBefore(countDepth, countDepth, countDepth, countDepth, countDepth))

	return a.Router(), nil
}

func main() {
	flags := benchsrv.ParseFlags()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	handler, err := newHandler()
	if err == nil {
		err = benchsrv.ServeHTTP(ctx, flags, handler)
	}
	if err != nil {
		_, _ = os.Stderr.WriteString("rivaas server: " + err.Error() + "\n")
		os.Exit(1)
	}
}
