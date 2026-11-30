package todos

import (
	"bytes"
	"encoding/csv"
	"strconv"

	"example.com/playground/app"
	"github.com/gowuwu/gowuwu"
)

// CSV is a raw result with its own Content-Type.
type CSV struct {
	Type string `http:"header=Content-Type" default:"text/csv"`
	Data []byte `result:"*"`
}

func (s *Service) Export(c *app.Ctx[gowuwu.NoInput]) (CSV, gowuwu.NoErrors) {
	var b bytes.Buffer
	w := csv.NewWriter(&b)
	_ = w.Write([]string{"id", "title", "by", "team", "archived"})
	err := s.db.View(func(all []Todo) {
		for _, t := range all {
			_ = w.Write([]string{strconv.Itoa(t.ID), t.Title, t.By, t.Team, strconv.FormatBool(t.Archived)})
		}
	})
	w.Flush()
	return CSV{Data: b.Bytes()}, err
}
