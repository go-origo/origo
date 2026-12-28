// Package shapes has a command for each shape the TypeScript client knows.
package shapes

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/tsclient/testdata/admin"
	"github.com/go-origo/origo/web"
)

// Thing has a field of each type.
type Thing struct {
	Any      any                `json:"any"`
	Admin    *admin.Thing       `json:"admin"`
	At       time.Time          `json:"at"`
	Bytes    []byte             `json:"bytes"`
	Children []Thing            `json:"children"`
	Class    string             `json:"class"`
	Inline   struct{ X, Y int } `json:"inline"`
	Labels   map[string]int     `json:"labels"`
	Later    *time.Time         `json:"later,omitzero"`
	Maybe    []*float64         `json:"maybe"`
	Name     string             `json:"full name"`
	Seen     map[string]*Tick   `json:"seen"`
	Wait     time.Duration      `json:"wait"`
}

// Page is a generic type.
type Page[T any] struct {
	Items []T  `json:"items"`
	Next  *int `json:"next"`
}

// Everything reads its input from everywhere.
type Everything struct {
	ID      string                  `json:"id"`
	Size    int                     `json:"size" http:"query=page_size"`
	Key     string                  `json:"key" http:"header=Idempotency-Key" validate:"required"`
	Tags    []string                `json:"tags" http:"header=X-Tag"`
	Trace   string                  `http:"header=X-Trace"`
	Session string                  `http:"cookie=sid"`
	Note    core.Sometimes[*string] `json:"note"`
	Wait    time.Duration           `json:"wait" validate:"max=1h"`
	Thing   *admin.Thing            `json:"thing"`
}

// Echo is what Everything held.
type Echo struct {
	ID, Key, Trace, Session string
	Tags                    []string
	Size                    int
	Note                    string
	Wait                    time.Duration
}

// Locked is an error with several fields.
type Locked struct {
	core.Conflict[Locked]
	By    admin.Thing `json:"by"`
	Until *time.Time  `json:"until"`
}

// Broke is an error without fields.
type Broke struct{ core.Forbidden[Broke] }

// Put echoes its input, or fails for the IDs "locked" and "broke".
func Put(_ context.Context, in Everything) (Echo, core.Err2[Locked, Broke]) {
	switch in.ID {
	case "locked":
		return Echo{}, Locked{By: admin.Thing{Secret: "ada"}}
	case "broke":
		return Echo{}, Broke{}
	case "bug":
		return Echo{}, errors.New("secret detail")
	}
	note := "absent"
	if v, sent := in.Note.Get(); sent && v == nil {
		note = "null"
	} else if sent {
		note = *v
	}
	return Echo{ID: in.ID, Key: in.Key, Trace: in.Trace, Session: in.Session, Tags: in.Tags, Size: in.Size, Note: note, Wait: in.Wait}, nil
}

// Things returns a page.
func Things(context.Context, core.NoInput) (Page[Thing], core.NoErrors) {
	return Page[Thing]{Items: []Thing{{Name: "a", Maybe: []*float64{nil}, Seen: map[string]*Tick{"b": nil}}}}, nil
}

// Newest finds nothing.
func Newest(context.Context, core.NoInput) (*Thing, core.NoErrors) { return nil, nil }

// Inherited is an input with the name of a member that every JavaScript object has.
type Inherited struct {
	Constructor string `json:"constructor"`
}

// Built returns its input.
func Built(_ context.Context, in Inherited) (string, core.NoErrors) { return in.Constructor, nil }

// File is an answer that is no JSON.
type File struct {
	Type string `http:"header=Content-Type" default:"text/csv"`
	Body []byte `result:"*"`
}

// Path is a path with slashes.
type Path struct {
	Path string `json:"path"`
}

// Download returns its path.
func Download(_ context.Context, in Path) (File, core.NoErrors) {
	return File{Body: []byte(in.Path)}, nil
}

// Changed has no result with the status 204.
type Changed struct {
	Status int      `http:"status=200,204"`
	Names  []string `result:"*"`
}

// Changes never finds any.
func Changes(context.Context, core.NoInput) (Changed, core.NoErrors) {
	return Changed{Status: http.StatusNoContent}, nil
}

// Count is the input of Watch.
type Count struct {
	N int `json:"n" validate:"max=100"`
}

// Tick is one item of Watch.
type Tick struct {
	N int `json:"n"`
}

// Watch counts to N, and fails with Broke for a negative one after an item.
func Watch(ctx context.Context, in Count, s *core.Stream[Tick]) core.Err[Broke] {
	for n := range max(in.N, 1) {
		if err := s.Send(Tick{N: n}); err != nil {
			return err
		}
	}
	if in.N < 0 {
		return Broke{}
	}
	if in.N == 100 {
		<-ctx.Done()
	}
	return nil
}

// Internal is a type that only Hidden uses.
type Internal struct {
	Debug string `json:"debug"`
}

// Leave sends the browser to another site.
func Leave(context.Context, core.NoInput) (core.Redirect, core.NoErrors) {
	return core.Redirect{URL: "https://example.com"}, nil
}

// Hidden is left out of the client, with its type.
func Hidden(context.Context, core.NoInput) (Internal, core.NoErrors) {
	return Internal{}, nil
}

// Routes registers the commands.
func Routes(a *core.App) {
	a.HTTP("PUT /things/{id}").Command(Put)
	a.HTTP("GET /things").Doc(core.Doc{OperationID: "delete", Summary: "Closes */ a comment", Description: "first\nsecond"}).Command(Things)
	a.HTTP("GET /things/newest").Command(Newest)
	a.HTTP("GET /built").Command(Built)
	a.HTTP("GET /files/{path...}").Command(Download)
	a.HTTP("GET /changes").Command(Changes)
	a.HTTP("POST /watch").Stream(Watch)
	a.HTTP("GET /hidden", web.Undocumented()).Command(Hidden)
	a.HTTP("GET /leave").Command(Leave)
	a.HTTP("GET /raw").Handler(http.NotFoundHandler())
	a.HTTP("GET /health").Doc(core.Doc{OperationID: "health-check"}).
		Command(func(context.Context, core.NoInput) (string, core.NoErrors) { return "ok", nil })
}
