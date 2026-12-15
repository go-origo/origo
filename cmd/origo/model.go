package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/check"
)

const modelShowUsage = `usage: origo model:show [--json] [Name] [packages]

model:show describes a database model as the runtime maps it: its table, its
columns with their Go fields and types, its relationships with the keys they
join on, its WithCount fields and its hooks. It reads the source with the
rules of database/model, without the app or a database. Without a name it
lists the models.

Name is a type such as Post, or one qualified by its package, such as
models.Post. Packages default to ./...

`

func modelShowCmd(ctx context.Context, dir string, args []string, e env) int {
	fs := flag.NewFlagSet("origo model:show", flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	asJSON := fs.Bool("json", false, "print JSON")
	fs.Usage = func() {
		_, _ = io.WriteString(e.stderr, modelShowUsage)
		fs.PrintDefaults()
	}
	pos, code := parseFlags(fs, args)
	if code >= 0 {
		return code
	}
	var ref string
	if len(pos) > 0 {
		ref, pos = pos[0], pos[1:]
	}
	if len(pos) == 0 {
		pos = []string{"./..."}
	}
	models, err := check.Models(ctx, dir, pos...)
	if err != nil {
		_, _ = fmt.Fprintf(e.stderr, "origo model:show: %v\n", err)
		return 2
	}
	if ref != "" {
		found, suggest := check.FindModel(models, ref)
		switch {
		case len(found) == 0:
			msg := fmt.Sprintf("origo model:show: no model %s in %s", ref, strings.Join(pos, " "))
			if suggest != "" {
				msg += fmt.Sprintf(" (did you mean %s?)", suggest)
			}
			_, _ = fmt.Fprintln(e.stderr, msg)
			return 2
		case len(found) > 1:
			_, _ = fmt.Fprintf(e.stderr, "origo model:show: %s names %d models:\n", ref, len(found))
			for _, m := range found {
				_, _ = fmt.Fprintf(e.stderr, "  %s.%s\n", m.Package, m.Name[strings.LastIndexByte(m.Name, '.')+1:])
			}
			return 2
		}
		models = found
	}
	if *asJSON {
		var v any = models
		if ref != "" {
			v = models[0]
		}
		b, err := channel.MarshalJSON(v)
		if err != nil {
			_, _ = fmt.Fprintf(e.stderr, "origo model:show: %v\n", err)
			return 2
		}
		_, _ = fmt.Fprintf(e.stdout, "%s\n", b)
		return 0
	}
	if ref == "" {
		writeModelList(e.stdout, models)
		return 0
	}
	writeModel(e.stdout, models[0])
	return 0
}

func writeModelList(w io.Writer, models []check.Model) {
	if len(models) == 0 {
		_, _ = fmt.Fprintln(w, "no models")
		return
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "MODEL\tTABLE\tCOLUMNS\tRELATIONS\tAT")
	for _, m := range models {
		table := tableOf(m)
		if len(m.Errors) > 0 {
			table = "invalid"
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%s:%d\n", m.Name, table, len(m.Columns), len(m.Relations), m.File, m.Line)
	}
	_ = tw.Flush()
}

func tableOf(m check.Model) string {
	if m.Table == "" {
		return "(TableName)"
	}
	return m.Table
}

func writeModel(w io.Writer, m check.Model) {
	_, _ = fmt.Fprintf(w, "%s  %s:%d\n", m.Name, m.File, m.Line)
	if len(m.Errors) > 0 {
		_, _ = fmt.Fprintln(w, "\nThe runtime rejects this model:")
		for _, e := range m.Errors {
			_, _ = fmt.Fprintf(w, "  %s\n", e)
		}
		if len(m.Columns) == 0 {
			return
		}
	}
	_, _ = fmt.Fprintf(w, "table  %s\n\n", tableOf(m))
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "COLUMN\tFIELD\tTYPE\tATTRIBUTES")
	for _, c := range m.Columns {
		var attrs []string
		for _, a := range []struct {
			on   bool
			text string
		}{{c.Key != "", c.Key}, {c.Nullable, "nullable"}, {c.Role != "", c.Role}, {c.Default, "default"}, {c.JSON, "json"}} {
			if a.on {
				attrs = append(attrs, a.text)
			}
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", c.Name, c.Field, c.Type, strings.Join(attrs, ", "))
	}
	_ = tw.Flush()
	if len(m.Relations) > 0 {
		_, _ = fmt.Fprintln(w)
		tw = tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "RELATION\tKIND\tMODEL\tKEYS")
		for _, r := range m.Relations {
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", r.Name, r.Kind, r.Model, relationKeys(r))
		}
		_ = tw.Flush()
	}
	if len(m.Counts) > 0 {
		_, _ = fmt.Fprintln(w)
		for _, c := range m.Counts {
			_, _ = fmt.Fprintf(w, "count  %s counts %s\n", c.Field, c.Relation)
		}
	}
	if len(m.Hooks) > 0 {
		_, _ = fmt.Fprintf(w, "\nhooks  %s\n", strings.Join(m.Hooks, ", "))
	}
}

func relationKeys(r check.ModelRelation) string {
	switch r.Kind {
	case "belongs_to":
		return fmt.Sprintf("%s -> %s", r.ForeignKey, r.OwnerKey)
	case "has_one", "has_many":
		return fmt.Sprintf("%s <- %s", r.LocalKey, r.ForeignKey)
	case "belongs_to_many":
		return fmt.Sprintf("via %s (%s)", r.Pivot, r.PivotKeys)
	}
	return ""
}
