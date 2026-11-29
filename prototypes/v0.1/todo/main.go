package main

import (
	"cmp"
	"maps"
	"slices"
	"sync"
	"time"

	"example.com/timeout"
	"example.com/zone"
	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/cli"
	"github.com/gowuwu/gowuwu/cron"
	"github.com/gowuwu/gowuwu/mcp"
	"github.com/gowuwu/gowuwu/web"
)

// App is the app, its groups and its commands. Each line adds an extension to all of them.
type App struct {
	gowuwu.App[App]
	web.Routes[App]
	cli.CommandLine[App]  // .CLI
	mcp.Tools[App]        // .MCP
	cron.Jobs[App]        // .Cron
	timeout.Timeouts[App] // 30s for every command; .Timeout changes it
	zone.Zones[App]       // .DefaultZone and c.Ext().Zone
}

type Ctx[In any] = gowuwu.AppCtx[App, In]

type Todo struct {
	ID      int
	Title   string
	Done    bool
	Created time.Time
}

type ListTodos struct{ Done *bool }
type TodoID struct{ ID int }
type NewTodo struct {
	Title string `validate:"required,max=100"`
}
type EditTodo struct {
	ID    int
	Title string `validate:"required,max=100"`
	Done  bool
}

var ErrNotFound = gowuwu.NotFound("todo not found")

type Todos struct {
	mu   sync.Mutex
	last int
	all  map[int]Todo
}

func (t *Todos) List(c *gowuwu.Ctx[ListTodos]) ([]Todo, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	todos := slices.SortedFunc(maps.Values(t.all), func(a, b Todo) int { return cmp.Compare(a.ID, b.ID) })
	return slices.DeleteFunc(todos, func(todo Todo) bool { return c.In.Done != nil && todo.Done != *c.In.Done }), nil
}

func (t *Todos) Get(c *gowuwu.Ctx[TodoID]) (Todo, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	todo, ok := t.all[c.In.ID]
	if !ok {
		return Todo{}, ErrNotFound
	}
	return todo, nil
}

// Create uses the zone extension.
func (t *Todos) Create(c *Ctx[NewTodo]) (Todo, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.last++
	t.all[t.last] = Todo{ID: t.last, Title: c.In.Title, Created: time.Now().In(c.Ext().Zone())}
	return t.all[t.last], nil
}

func (t *Todos) Update(c *gowuwu.Ctx[EditTodo]) (Todo, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	todo, ok := t.all[c.In.ID]
	if !ok {
		return Todo{}, ErrNotFound
	}
	todo.Title, todo.Done = c.In.Title, c.In.Done
	t.all[todo.ID] = todo
	return todo, nil
}

func (t *Todos) Delete(c *gowuwu.Ctx[TodoID]) (gowuwu.NoOutput, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.all[c.In.ID]; !ok {
		return nil, ErrNotFound
	}
	delete(t.all, c.In.ID)
	return nil, nil
}

func (t *Todos) Export(c *gowuwu.Ctx[ListTodos]) (gowuwu.Stream[Todo], error) {
	todos, err := t.List(c)
	if err != nil {
		return nil, err // before the stream
	}
	return func(yield func(Todo, error) bool) {
		for _, todo := range todos {
			if !yield(todo, nil) { // an error here is during the stream
				return
			}
		}
	}, nil
}

func (t *Todos) Cleanup(c *gowuwu.Ctx[gowuwu.NoInput]) (gowuwu.NoOutput, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	maps.DeleteFunc(t.all, func(_ int, todo Todo) bool { return todo.Done })
	return nil, nil
}

var tokyo = time.FixedZone("Tokyo", 9*60*60)

func newApp() *App {
	todos := &Todos{last: 1, all: map[int]Todo{1: {ID: 1, Title: "Buy milk"}}}

	app := gowuwu.NewApp[App]()
	app.Add(todos.Cleanup).CLI().Cron("0 3 * * *")

	g := app.Group().Path("/todos").Timeout(5 * time.Second).DefaultZone(tokyo) // everything below
	g.Add(todos.List).CLI().Get("").MCP(mcp.ReadOnly)
	g.Add(todos.Create).CLI().Post("").Status(201)
	g.Add(todos.Export).CLI().Get("/export").Timeout(time.Minute) // only this one

	one := g.Group().Path("/{id}").Errors(ErrNotFound)
	one.Add(todos.Get).CLI().Get("").MCP(mcp.ReadOnly)
	one.Add(todos.Update).CLI().Put("").MCP()
	one.Add(todos.Delete).CLI().Delete("")
	app.Handle("POST /mcp", app.MCPHandler())
	return app
}

func main() { newApp().Run() }
