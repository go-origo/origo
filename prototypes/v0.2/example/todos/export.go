package todos

import (
	"example.com/todoapp/app"
	"github.com/gowuwu/gowuwu"
)

type CSV struct {
	Type string `http:"header=Content-Type" default:"text/csv"`
	Data []byte `result:"*"`
}

func (s *Service) Export(c *app.Ctx[gowuwu.NoInput]) (CSV, gowuwu.NoErrors) {
	return CSV{Data: []byte("1,Milk\n")}, nil
}
