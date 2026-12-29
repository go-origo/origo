// Command grpcapp serves the todo scheduling command over HTTP and gRPC. Run
// "grpcapp proto" to print the proto3 schema.
package main

import (
	"context"
	"io"
	"time"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/cli"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/examples/todoapp/auth"
	"github.com/go-origo/origo/examples/todoapp/todos"
	"github.com/go-origo/origo/grpc"
	"github.com/go-origo/origo/web"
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

// App is the app: core, and the extension that adds GRPC.
type App struct {
	core.Core[App]
	grpc.Services[App]
}

// options describes the app. rpc is a parameter so tests can serve it on a bufconn.
func options(rpc *grpc.Server) origo.Options[App] {
	return origo.Options[App]{
		Name: "todo-grpc",
		Channels: []core.Channel{
			web.New(web.Config{Addr: "127.0.0.1:8081"}),
			cli.New(cli.Config{}),
			rpc,
		},
		Register: func(app *App) {
			app.HTTP("POST /windows").GRPC("todo.v1.Todos/ScheduleWindow").Command(scheduleWindow)
			app.CLI("proto").Doc(core.Doc{Summary: "Print the proto3 schema"}).
				Command(func(context.Context, core.NoInput) (protoFile, core.NoErrors) {
					schema, err := grpc.Proto(app)
					return protoFile(schema), err
				})
		},
	}
}

// protoFile prints as the raw .proto text on the CLI.
type protoFile []byte

func (p protoFile) CLIFormat(w io.Writer) error {
	_, err := w.Write(p)
	return err
}

func main() {
	origo.Run(options(grpc.New(grpc.Config{Addr: "127.0.0.1:9090", Reflection: true, Health: true})))
}
