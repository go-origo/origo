// Command grpcapp serves the todo scheduling command over HTTP and gRPC.
package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/origo-go/origo/core"
	"github.com/origo-go/origo/examples/todoapp/auth"
	"github.com/origo-go/origo/examples/todoapp/todos"
	"github.com/origo-go/origo/grpc"
	"github.com/origo-go/origo/web"
)

type windowInput struct {
	Start time.Duration `json:"start" grpc:"field=1" validate:"min=1s"`
	End   time.Duration `json:"end" grpc:"field=2" validate:"min=1s"`
}

func (in windowInput) Validate(ctx context.Context) error {
	window := todos.WindowInput{Start: in.Start, End: in.End}
	return window.Validate(ctx)
}

type windowOutput struct {
	Span time.Duration `json:"span" grpc:"field=1"`
	By   string        `json:"by" grpc:"field=2"`
}

func scheduleWindow(ctx context.Context, in windowInput) (windowOutput, core.NoErrors) {
	out, err := todos.ScheduleWindow(ctx, todos.WindowInput{
		Start: in.Start,
		End:   in.End,
		User:  auth.User{Name: "demo"},
	})
	return windowOutput(out), err
}

func newApp(rpc *grpc.Server) *core.App {
	app := core.New(core.App{}, web.New(web.Config{Addr: "127.0.0.1:8081"}), rpc)
	app.HTTP("POST /windows").GRPC("todo.v1.Todos/ScheduleWindow").Command(scheduleWindow)
	return app
}

func main() {
	exportProto := flag.Bool("proto", false, "print the proto3 schema and exit")
	flag.Parse()
	app := newApp(grpc.New(grpc.Config{Addr: "127.0.0.1:9090", Reflection: true, Health: true}))
	if *exportProto {
		schema, err := grpc.Proto(app)
		if err != nil {
			log.Fatal(err)
		}
		if _, err := os.Stdout.Write(schema); err != nil {
			log.Fatal(err)
		}
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	context.AfterFunc(ctx, stop)
	err := app.Exec(ctx, flag.Args()...)
	stop()
	if err != nil {
		log.Fatal(err)
	}
}
