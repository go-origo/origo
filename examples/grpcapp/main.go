// Command grpcapp serves the todo scheduling command over HTTP and gRPC. Run
// "grpcapp proto" to print the proto3 schema.
package main

import (
	"cmp"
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

// options describes the app. Importing origo/grpc adds the gRPC channel once it
// has an address: GRPC_ADDR in .env, or the default below.
func options() origo.Options[core.App] {
	return origo.Options[core.App]{
		Config: origo.Config{
			App:  origo.AppConfig{Name: "todo-grpc"},
			HTTP: &web.Config{Addr: "127.0.0.1:8081"},
			CLI:  &cli.Config{},
		},
		Configure: func(cfg *origo.Config, _ *origo.Env) {
			rpc := origo.Section[grpc.Config](cfg)
			rpc.Addr = cmp.Or(rpc.Addr, "127.0.0.1:9090")
			rpc.Reflection, rpc.Health = true, true
		},
		Routes: func(app *core.App) {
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
	origo.Run(options())
}
