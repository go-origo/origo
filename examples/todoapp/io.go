package main

import (
	"encoding/csv"
	"errors"
	"io"
	"iter"
	"strings"
	"time"

	"github.com/gowuwu/gowuwu/app"
)

type ExportTodos struct{ User User }

func (t *Todos) Export(c *app.Ctx[ExportTodos]) iter.Seq2[Todo, error] {
	return t.db.All(c, c.Input.User.Org)
}

type ImportTodos struct {
	User  User
	Org   Org
	Batch string    `plugin:"reqid.id"`
	CSV   io.Reader `body:"raw"`
}

type ImportResult struct {
	Batch string `json:"batch"`
	Added int    `json:"added"`
}

func (t *Todos) Import(c *app.Ctx[ImportTodos]) (ImportResult, error) {
	in := c.Input
	res := ImportResult{Batch: in.Batch}
	r := csv.NewReader(in.CSV)
	r.FieldsPerRecord = -1
	for line := 1; ; line++ {
		rec, err := r.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return res, ErrBadCSV.Detail("line %d: %v", line, err)
		}
		title := strings.TrimSpace(rec[0])
		if title == "" || len(title) > 200 {
			return res, ErrBadCSV.Detail("line %d: title must be 1-200 characters", line)
		}
		var due *time.Time
		if len(rec) > 1 && rec[1] != "" {
			d, err := time.Parse("2006-01-02", rec[1])
			if err != nil {
				return res, ErrBadCSV.Detail("line %d: due must be YYYY-MM-DD", line)
			}
			due = &d
		}
		if _, err := t.create(c, in.User, in.Org, title, due); err != nil {
			return res, err
		}
		res.Added++
	}
	c.Log().Info("import done", "batch", res.Batch, "added", res.Added)
	return res, nil
}
