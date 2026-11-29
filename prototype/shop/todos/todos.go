package todos

import (
	"github.com/gowuwu/gowuwu"
	"shop/app"
)

type NewTodo struct {
	Title string `validate:"required"`
}

type Todo struct{ Title, Lang, Zone, By string }

type Todos struct{}

func (t *Todos) Create(c *app.Ctx[NewTodo]) (Todo, error) {
	user, err := c.Ext().User()
	if err != nil {
		return Todo{}, err
	}
	return Todo{c.In.Title, c.Ext().Lang(), c.Ext().Zone().String(), user.Name}, nil
}

func (t *Todos) Hello(c *app.Ctx[gowuwu.NoInput]) (string, error) {
	return "hello (" + c.Ext().Lang() + ")", nil
}

func (t *Todos) Count(c *gowuwu.Ctx[gowuwu.NoInput]) (int, error) { return 3, nil }
