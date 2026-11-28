package main

import (
	"encoding/csv"
	"errors"
	"io"
	"iter"
	"strings"
	"time"
	"unicode/utf8"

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

func (t *Todos) Import(c *app.Ctx[ImportTodos]) (app.Response[ImportResult], error) {
	in := c.Input
	r := csv.NewReader(in.CSV)
	r.FieldsPerRecord = -1

	var pending []Todo
	for {
		rec, err := r.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			var pe *csv.ParseError
			if errors.As(err, &pe) {
				return app.Response[ImportResult]{}, ErrBadCSV.Detail("line %d: %v", pe.Line, pe.Err)
			}
			return app.Response[ImportResult]{}, ErrBadCSV.Detail("%v", err)
		}
		line, _ := r.FieldPos(0)
		title := strings.TrimSpace(rec[0])
		if n := utf8.RuneCountInString(title); n == 0 || n > 200 {
			return app.Response[ImportResult]{}, ErrBadCSV.Detail("line %d: title must be 1-200 characters", line)
		}
		if title == "inbox" {
			return app.Response[ImportResult]{}, ErrBadCSV.Detail(`line %d: title "inbox" is reserved`, line)
		}
		var due *time.Time
		if len(rec) > 1 && strings.TrimSpace(rec[1]) != "" {
			d, err := time.Parse("2006-01-02", strings.TrimSpace(rec[1]))
			if err != nil {
				return app.Response[ImportResult]{}, ErrBadCSV.Detail("line %d: due must be YYYY-MM-DD", line)
			}
			endOfDay := d.AddDate(0, 0, 1).Add(-time.Second)
			if endOfDay.Before(time.Now().UTC()) {
				return app.Response[ImportResult]{}, ErrBadCSV.Detail("line %d: due must be in the future", line)
			}
			due = &endOfDay
		}
		pending = append(pending, Todo{
			Org:    in.Org.ID,
			Owner:  in.User.ID,
			Title:  title,
			Due:    due,
			Status: StatusOpen,
		})
	}

	max := in.Org.Plan.MaxTodos()
	inserted, ok, err := t.db.InsertBatchIfUnderLimit(c, in.Org.ID, max, pending)
	if err != nil {
		return app.Response[ImportResult]{}, err
	}
	if !ok {
		return app.Response[ImportResult]{}, ErrTooMany.With(Quota{Max: max})
	}

	res := ImportResult{Batch: in.Batch, Added: len(inserted)}
	c.Log().Info("import done", "batch", res.Batch, "added", res.Added)
	return app.OK(res), nil
}
