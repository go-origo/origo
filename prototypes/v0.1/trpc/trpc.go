// Package trpc is a STUB of a community channel: one HTTP endpoint that runs every command
// marked with .TRPC(). It uses only gowuwu's public API, and doesn't know the web package.
package trpc

import (
	"errors"
	"io"
	"net/http"
	"path"

	"github.com/gowuwu/gowuwu"
)

type Procedures[S any] struct{ gowuwu.Ext[S] }

// TRPC makes this command a procedure.
func (p *Procedures[S]) TRPC() *S { return p.SetCommand(procedure{}) }

type procedure struct{}

func (*Procedures[S]) Extend(app *gowuwu.Group) {
	app.Each(func(cmd *gowuwu.Command) error {
		if _, ok := cmd.Find[procedure](); ok {
			if cmd.Stream {
				return errors.New("trpc: streams aren't supported")
			}
			cmd.Expose("trpc", cmd.Name)
		}
		return nil
	})
}

// TRPCHandler serves the procedures below this place: POST .../todos.create.
func (p *Procedures[S]) TRPCHandler() http.Handler {
	here := p.Here()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var out any
		err := error(gowuwu.NotFound("no such procedure"))
		for _, cmd := range here.Commands() {
			if name, ok := cmd.Exposed("trpc"); ok && name == path.Base(r.URL.Path) {
				body, _ := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
				err = cmd.Run(r.Context(), gowuwu.Request{Channel: "trpc", Meta: r.Header.Get, Read: gowuwu.ReadJSON(body, cmd.Fields)},
					func(v any) error { out = v; return nil })
			}
		}
		reply := map[string]any{"result": map[string]any{"data": out}}
		if err != nil {
			reply = map[string]any{"error": map[string]any{"message": err.Error()}}
		}
		w.Header().Set("Content-Type", "application/json")
		b, _ := gowuwu.JSON(reply)
		_, _ = w.Write(b)
	})
}
