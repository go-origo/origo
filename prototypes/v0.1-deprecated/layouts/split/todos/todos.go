// Package todos has this app's commands. It imports app, and never main.
package todos

import "layouts/split/app"

type NewTodo struct {
	Title string `validate:"required"`
}

type Todos struct{}

func (t *Todos) Create(c *app.Ctx[NewTodo]) (string, error) {
	return c.In.Title + " by " + c.Ext().MustUser().Name, nil
}
