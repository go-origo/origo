// Package trpc lets tRPC v11 clients run commands over HTTP. It uses only public APIs.
package trpc

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"sync"

	"github.com/gowuwu/gowuwu"
)

// Procedures connects commands to tRPC. A procedure has the name of its command.
type Procedures[S any] struct{ gowuwu.Ext[S] }

// Query reads something, with GET. Mutation changes something, with POST. Subscription is
// for a gowuwu.Stream.
func (p *Procedures[S]) Query() *S        { return p.SetCommand(query) }
func (p *Procedures[S]) Mutation() *S     { return p.SetCommand(mutation) }
func (p *Procedures[S]) Subscription() *S { return p.SetCommand(subscription) }

// TRPCHandler serves the procedures below this place, under any path that ends with "/". It
// builds the app if nothing else does: use app.Build first to see errors at the start.
func (p *Procedures[S]) TRPCHandler() http.Handler {
	s, _ := p.Find[*server]()
	return &handler{server: s, here: p.Here()}
}

// TRPCSchema describes the procedures below this place, for a TypeScript generator.
func (p *Procedures[S]) TRPCSchema() ([]byte, error) {
	here := p.Here()
	if err := here.Build(); err != nil {
		return nil, err
	}
	type object = map[string]any
	schemas, procedures := gowuwu.NewSchemas("#/$defs/"), object{}
	for _, cmd := range here.Commands() {
		name, ok := cmd.Exposed("trpc")
		if !ok {
			continue
		}
		k, _ := cmd.Find[kind]()
		d, errs := object{"type": k, "description": cmd.Doc}, cmd.Errors
		if cmd.In != nil {
			d["input"] = schemas.Object(cmd.Fields)
			errs = append(errs[:len(errs):len(errs)], gowuwu.Invalid("the input is not valid"))
		}
		if cmd.Out != nil {
			d["output"] = schemas.Type(cmd.Out)
			d["tracked"] = cmd.Out.Implements(trackedT) // then the client gets {id, data}
		}
		list := []object{}
		for _, err := range append(errs, errInternal) {
			list = append(list, object{"code": codes[statusOf(err)].name, "message": err.Detail})
		}
		d["errors"] = list
		procedures[name] = d
	}
	return json.Marshal(object{"procedures": procedures, "$defs": schemas.Named()}, json.Deterministic(true))
}

// Tracked is for the items of a Subscription. After a lost connection, the client sends the
// last ID as the input lastEventId.
type Tracked interface{ EventID() string }

type kind string

const (
	query        kind = "query"
	mutation     kind = "mutation"
	subscription kind = "subscription"

	lastEventID = "lastEventId"
)

var trackedT = reflect.TypeFor[Tracked]()

// server is what all the handlers of one app share.
type server struct {
	build sync.Mutex
	live  context.Context // until the app stops: http.Server.Shutdown waits for streams
}

func (*Procedures[S]) Extend(app *gowuwu.Group) {
	live, stop := context.WithCancel(context.Background())
	app.Set(&server{live: live}) // TRPCHandler finds it from any place
	app.Each(connect)
	app.Ready(func(cmds []*gowuwu.Command) error {
		for _, cmd := range cmds {
			if _, ok := cmd.Exposed("trpc"); ok && cmd.Stream {
				app.Start(func(ctx context.Context, _ []*gowuwu.Command) error {
					<-ctx.Done()
					stop()
					return nil
				})
				break
			}
		}
		return nil
	})
}

func connect(cmd *gowuwu.Command) error {
	k, ok := cmd.Find[kind]()
	if !ok {
		return nil
	}
	cmd.Expose("trpc", cmd.Name)
	var errs []error
	if cmd.Stream != (k == subscription) {
		errs = append(errs, errors.New("trpc: a gowuwu.Stream needs Subscription, and Subscription needs a gowuwu.Stream"))
	}
	if strings.ContainsAny(cmd.Name, ",/") {
		errs = append(errs, fmt.Errorf("trpc: the name %q can't have , or /: add .Name(\"...\")", cmd.Name))
	}
	if cmd.Out != nil && !cmd.Out.Implements(trackedT) && reflect.PointerTo(cmd.Out).Implements(trackedT) {
		errs = append(errs, fmt.Errorf("trpc: the receiver of (%v).EventID must not be a pointer", cmd.Out))
	}
	for _, f := range cmd.Fields {
		if k == subscription && strings.EqualFold(f.Name, lastEventID) && (f.Name != lastEventID || f.Type.Kind() != reflect.String) {
			errs = append(errs, fmt.Errorf("trpc: %v.%s must be a string with the tag `json:\"lastEventId\"`", cmd.In, f.Name))
		}
	}
	return errors.Join(errs...)
}
