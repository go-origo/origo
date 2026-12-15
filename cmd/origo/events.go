package main

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/check"
	"github.com/go-origo/origo/internal/manifest"
)

const eventsUsage = `usage: origo event:list --dispatches [--json] [packages]

With --dispatches, event:list adds to the events the app declares (who may
subscribe, who listens) where the source dispatches each one: the calls to
Dispatch that the analyzer finds in packages (default ./...). An event that
is dispatched but that nothing declares shows too, and so does a dispatch
whose event name is not a constant. Without --dispatches, the app answers
event:list itself.

`

// eventRow is one event of event:list --dispatches.
type eventRow struct {
	Name       string           `json:"name"`
	Keyed      bool             `json:"keyed,omitzero"`
	Subscribe  string           `json:"subscribe,omitzero"`
	Listeners  []string         `json:"listeners,omitzero"`
	Dispatches []check.Dispatch `json:"dispatches"`
}

// eventsCmd runs event:list --dispatches; it reports false when the
// arguments have no --dispatches, for the app to answer.
func eventsCmd(ctx context.Context, dir, pkg string, args []string, e env) (int, bool) {
	i := slices.IndexFunc(args, func(a string) bool { return a == "--dispatches" || a == "-dispatches" })
	if i < 0 || slices.Contains(args[:i], "--") {
		return 0, false
	}
	fs := flag.NewFlagSet("origo event:list", flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	fs.Bool("dispatches", true, "add where the source dispatches each event")
	asJSON := fs.Bool("json", false, "print JSON")
	fs.Usage = func() {
		_, _ = io.WriteString(e.stderr, eventsUsage)
		fs.PrintDefaults()
	}
	patterns, code := parseFlags(fs, args)
	if code >= 0 {
		return code, true
	}
	if len(patterns) == 0 {
		patterns = []string{"./..."}
	}
	m, err := appManifest(ctx, dir, pkg, e)
	if err != nil {
		_, _ = fmt.Fprintf(e.stderr, "origo event:list: %v\n", err)
		return 2, true
	}
	ds, err := check.Dispatches(ctx, dir, patterns...)
	if err != nil {
		_, _ = fmt.Fprintf(e.stderr, "origo event:list: %v\n", err)
		return 2, true
	}
	rows, unnamed := mergeEvents(m, ds)
	if *asJSON {
		b, err := channel.MarshalJSON(struct {
			Events  []*eventRow      `json:"events"`
			Unnamed []check.Dispatch `json:"unnamed"`
		}{rows, unnamed})
		if err != nil {
			_, _ = fmt.Fprintf(e.stderr, "origo event:list: %v\n", err)
			return 2, true
		}
		_, _ = fmt.Fprintf(e.stdout, "%s\n", b)
		return 0, true
	}
	writeEventRows(e.stdout, rows, unnamed)
	return 0, true
}

// mergeEvents joins the events m declares with the dispatches the source
// makes, by name, sorted by name; unnamed are the dispatches of no constant name.
func mergeEvents(m *manifest.Manifest, ds []check.Dispatch) (rows []*eventRow, unnamed []check.Dispatch) {
	short := func(id string) string {
		for _, c := range m.Commands {
			if c.ID == id {
				return manifest.ShortID(c)
			}
		}
		return id
	}
	byName := map[string]*eventRow{}
	for _, ev := range m.Events {
		r := &eventRow{Name: ev.Name, Keyed: ev.Keyed, Dispatches: []check.Dispatch{}}
		if ev.Subscribe != "" {
			r.Subscribe = short(ev.Subscribe)
		}
		for _, id := range ev.Listeners {
			r.Listeners = append(r.Listeners, short(id))
		}
		byName[ev.Name] = r
	}
	unnamed = []check.Dispatch{}
	for _, d := range ds {
		if d.Event == "" {
			unnamed = append(unnamed, d)
			continue
		}
		r := byName[d.Event]
		if r == nil {
			r = &eventRow{Name: d.Event, Keyed: d.Keyed}
			byName[d.Event] = r
		}
		r.Dispatches = append(r.Dispatches, d)
	}
	for _, r := range byName {
		rows = append(rows, r)
	}
	slices.SortFunc(rows, func(a, b *eventRow) int { return cmp.Compare(a.Name, b.Name) })
	return rows, unnamed
}

func writeEventRows(w io.Writer, rows []*eventRow, unnamed []check.Dispatch) {
	if len(rows) == 0 && len(unnamed) == 0 {
		_, _ = fmt.Fprintln(w, "no events")
		return
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "EVENT\tKEYED\tSUBSCRIBE\tLISTENERS\tDISPATCHED BY")
	for _, r := range rows {
		keyed := "no"
		if r.Keyed {
			keyed = "yes"
		}
		var by []string
		for _, d := range r.Dispatches {
			by = append(by, fmt.Sprintf("%s %s:%d", cmp.Or(d.Func, "package level"), d.File, d.Line))
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", r.Name, keyed, cmp.Or(r.Subscribe, "-"),
			cmp.Or(strings.Join(r.Listeners, ", "), "-"), cmp.Or(strings.Join(by, ", "), "- (never dispatched in these packages)"))
	}
	_ = tw.Flush()
	if len(unnamed) > 0 {
		_, _ = fmt.Fprintln(w, "\nDispatches whose event name is not a constant:")
		for _, d := range unnamed {
			_, _ = fmt.Fprintf(w, "  %s in %s %s:%d\n", d.Expr, cmp.Or(d.Func, "package level"), d.File, d.Line)
		}
	}
}
