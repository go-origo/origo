// Command fiber serves the benchmark HTTP contract on gofiber/fiber/v3.
package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/origo-go/origo/bench/competitors/internal/benchsrv"
)

func countDepth(c fiber.Ctx) error {
	depth, _ := c.Locals("depth").(int)
	c.Locals("depth", depth+1)
	return c.Next()
}

func newApp() *fiber.App {
	app := fiber.New()
	app.Get("/ping", func(c fiber.Ctx) error {
		return c.JSON(true)
	})
	app.Get("/jobs/:id", func(c fiber.Ctx) error {
		limit, err := benchsrv.ParseQueryInt(c.Query("limit"))
		if err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "invalid limit"})
		}
		return c.JSON(benchsrv.JobPage{ID: c.Params("id"), Limit: limit})
	})
	app.Post("/jobs", func(c fiber.Ctx) error {
		var in benchsrv.JobCreateIn
		if err := c.Bind().Body(&in); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": err.Error()})
		}
		if err := benchsrv.ValidateJobCreate(in.Name, time.Duration(in.Delay), in.Priority); err != nil {
			return c.Status(fiber.StatusUnprocessableEntity).JSON(fiber.Map{"error": err.Error()})
		}
		return c.JSON(in)
	})
	app.Get("/errors/:id", func(c fiber.Ctx) error {
		return c.Status(fiber.StatusNotFound).JSON(
			benchsrv.NewJobMissingProblem(c.Params("id")),
			"application/problem+json",
		)
	})
	app.Post("/echo/large", func(c fiber.Ctx) error {
		var in benchsrv.LargePayload
		if err := c.Bind().Body(&in); err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": err.Error()})
		}
		return c.JSON(in)
	})
	app.Get("/list", func(c fiber.Ctx) error {
		n, err := benchsrv.ParseQueryInt(c.Query("n"))
		if err != nil {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "invalid n"})
		}
		if err := benchsrv.ValidateListN(n); err != nil {
			return c.Status(fiber.StatusUnprocessableEntity).JSON(fiber.Map{"error": err.Error()})
		}
		return c.JSON(benchsrv.MakeItems(n))
	})
	app.Get("/mw/:id", countDepth, countDepth, countDepth, countDepth, countDepth, func(c fiber.Ctx) error {
		depth, _ := c.Locals("depth").(int)
		return c.JSON(benchsrv.MiddlewareResult{
			Job:   strings.ToUpper(c.Params("id")),
			Depth: depth,
		})
	})
	return app
}

func run() error {
	flags := benchsrv.ParseFlags()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var boundMetrics string
	if flags.MetricsAddr != "" {
		metricsSrv, metricsLn, err := benchsrv.ListenMetrics(flags.MetricsAddr)
		if err != nil {
			return err
		}
		defer func() { _ = metricsSrv.Close() }()
		boundMetrics = metricsLn.Addr().String()
	}

	listener, err := net.Listen("tcp", flags.Addr)
	if err != nil {
		return err
	}
	defer func() { _ = listener.Close() }()

	_, _ = fmt.Println(listener.Addr().String())
	if boundMetrics != "" {
		_, _ = fmt.Println(boundMetrics)
	}

	app := newApp()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = app.ShutdownWithContext(shutdownCtx)
	}()

	err = app.Listener(listener, fiber.ListenConfig{
		DisableStartupMessage: true,
	})
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

func main() {
	if err := run(); err != nil {
		_, _ = os.Stderr.WriteString("fiber server: " + err.Error() + "\n")
		os.Exit(1)
	}
}
