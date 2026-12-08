// Command gin serves the benchmark HTTP contract on gin-gonic/gin.
package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/go-origo/origo/bench/competitors/internal/benchsrv"
)

func countDepth(c *gin.Context) {
	ctx := c.Request.Context()
	c.Request = c.Request.WithContext(benchsrv.ContextWithDepth(ctx, benchsrv.DepthFromContext(ctx)+1))
	c.Next()
}

func newHandler(quiet bool) http.Handler {
	gin.SetMode(gin.ReleaseMode)
	if quiet {
		gin.DefaultWriter = io.Discard
		gin.DefaultErrorWriter = io.Discard
	}
	r := gin.New()
	r.GET("/ping", func(c *gin.Context) {
		c.JSON(http.StatusOK, true)
	})
	r.GET("/jobs/:id", func(c *gin.Context) {
		limit, err := benchsrv.ParseQueryInt(c.Query("limit"))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid limit"})
			return
		}
		c.JSON(http.StatusOK, benchsrv.JobPage{ID: c.Param("id"), Limit: limit})
	})
	r.POST("/jobs", func(c *gin.Context) {
		body, release, status, err := benchsrv.ReadJSONBody(c.Writer, c.Request, 1<<20)
		if err != nil {
			c.JSON(status, gin.H{"error": err.Error()})
			return
		}
		defer release()
		var in benchsrv.JobCreateIn
		if err := benchsrv.DecodeJSONStrictV1(body, &in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		if err := benchsrv.ValidateJobCreate(in.Name, time.Duration(in.Delay), in.Priority); err != nil {
			c.JSON(http.StatusUnprocessableEntity, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, in)
	})
	r.GET("/errors/:id", func(c *gin.Context) {
		body, _ := json.Marshal(benchsrv.NewJobMissingProblem(c.Param("id")))
		c.Data(http.StatusNotFound, "application/problem+json", body)
	})
	r.POST("/echo/large", func(c *gin.Context) {
		body, release, status, err := benchsrv.ReadJSONBody(c.Writer, c.Request, 8<<20)
		if err != nil {
			c.JSON(status, gin.H{"error": err.Error()})
			return
		}
		defer release()
		var in benchsrv.LargePayload
		if err := benchsrv.DecodeJSONStrictV1(body, &in); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, in)
	})
	r.GET("/list", func(c *gin.Context) {
		n, err := benchsrv.ParseQueryInt(c.Query("n"))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid n"})
			return
		}
		if err := benchsrv.ValidateListN(n); err != nil {
			c.JSON(http.StatusUnprocessableEntity, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, benchsrv.MakeItems(n))
	})
	r.GET("/mw/:id", countDepth, countDepth, countDepth, countDepth, countDepth, func(c *gin.Context) {
		c.JSON(http.StatusOK, benchsrv.MiddlewareResult{
			Job:   strings.ToUpper(c.Param("id")),
			Depth: benchsrv.DepthFromContext(c.Request.Context()),
		})
	})
	return r
}

func main() {
	flags := benchsrv.ParseFlags()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := benchsrv.ServeHTTP(ctx, flags, newHandler(flags.Quiet)); err != nil {
		_, _ = os.Stderr.WriteString("gin server: " + err.Error() + "\n")
		os.Exit(1)
	}
}
