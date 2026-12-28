package origo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/cron"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/manifest"
	"github.com/go-origo/origo/internal/runlock"
	"github.com/go-origo/origo/internal/term"
)

// scheduleNow is the clock schedule:list computes next runs from.
var scheduleNow = time.Now

// scheduledJob is a row of schedule:list.
type scheduledJob struct {
	ID       string    `json:"id"`
	Schedule string    `json:"schedule"`
	Location string    `json:"location,omitzero"`
	Overlap  bool      `json:"overlap,omitzero"`
	Every    string    `json:"every,omitzero"` // an @every job, which has no next run before the scheduler starts
	Next     time.Time `json:"next,omitzero"`

	OnOneRunner        bool `json:"onOneRunner,omitzero"`
	WithoutOverlapping bool `json:"withoutOverlapping,omitzero"`
	Locked             bool `json:"locked,omitzero"` // the lock of WithoutOverlapping is held
}

// options lists the options that lock the job, for the table.
func (r scheduledJob) options() string {
	var out []string
	if r.OnOneRunner {
		out = append(out, "one runner")
	}
	if r.WithoutOverlapping {
		out = append(out, "without overlapping")
	}
	return strings.Join(out, ", ")
}

func scheduleList[S any, P interface {
	*S
	Build() error
}](o Options[S], args []string, w, stderr io.Writer) error {
	fs := flags("schedule:list")
	asJSON := fs.Bool("json", false, "print JSON")
	pos, err := parse(fs, args, w)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return usage("takes no arguments, got %q", pos[0])
	}
	var rows []scheduledJob
	err = withAppCloser[S, P](o, func(a *S, built *core.Built, m *manifest.Manifest, c *closer) error {
		jobs, err := appJobs(a, built)
		if err != nil {
			return err
		}
		var locked []*core.Info
		if len(jobs) > 0 {
			if locked, err = cron.Locked(context.Background(), any(a).(cron.App)); err != nil {
				// The list is most useful when something is wrong.
				_, _ = fmt.Fprintf(stderr, "warning: cannot tell which jobs are locked: %s\n", term.Sanitize(err.Error()))
			}
		}
		ids := manifest.IDs(built)
		now := scheduleNow()
		if c.clock != nil {
			now = c.clock()
		}
		for _, j := range jobs {
			r := scheduledJob{
				ID: shortID(m, ids[j.Command]), Schedule: j.Schedule.String(), Overlap: j.Overlap,
				OnOneRunner: j.OnOneRunner, WithoutOverlapping: j.WithoutOverlapping,
				Locked: slices.Contains(locked, j.Command),
			}
			if loc := j.Schedule.Location(); loc != nil {
				r.Location = loc.String()
			}
			if every := j.Schedule.Every(); every > 0 {
				r.Every = every.String()
			} else {
				r.Next = j.Schedule.Next(now)
			}
			rows = append(rows, r)
		}
		if slices.ContainsFunc(rows, func(r scheduledJob) bool { return r.options() != "" }) && !sharedLocks(built) {
			_, _ = fmt.Fprintln(stderr, "warning: the memory cache keeps locks in one process, so OnOneRunner and WithoutOverlapping cannot see the other copies of the app: set CACHE_DRIVER to a store they share")
		}
		return nil
	})
	if err != nil {
		return err
	}
	if *asJSON {
		if rows == nil {
			rows = []scheduledJob{}
		}
		b, err := channel.MarshalJSON(struct {
			Jobs []scheduledJob `json:"jobs"`
		}{rows})
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(w, "%s\n", b)
		return err
	}
	if len(rows) == 0 {
		_, err := fmt.Fprintln(w, "no scheduled jobs")
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	options := slices.ContainsFunc(rows, func(r scheduledJob) bool { return r.options() != "" })
	header := "JOB\tSCHEDULE\tNEXT"
	if options {
		header = "JOB\tSCHEDULE\tOPTIONS\tNEXT"
	}
	_, _ = fmt.Fprintln(tw, header)
	for _, r := range rows {
		next := "every " + r.Every + " from start"
		if r.Every == "" {
			next = r.Next.Format("2006-01-02 15:04 MST")
		}
		if options {
			next = r.options() + "\t" + next
		}
		job := term.Sanitize(r.ID)
		if r.Locked {
			job += " [locked]"
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\n", job, term.Sanitize(r.Schedule), next)
	}
	return tw.Flush()
}

func scheduleClearCache[S any, P interface {
	*S
	Build() error
}](o Options[S], args []string, w io.Writer) error {
	pos, err := parse(flags("schedule:clear-cache"), args, w)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return usage("takes at most one job, such as todos.Service.PurgeExpired: see schedule:list")
	}
	return withApp[S, P](o, func(a *S, built *core.Built, m *manifest.Manifest) error {
		jobs, err := appJobs(a, built)
		if err != nil {
			return err
		}
		ids := manifest.IDs(built)
		var only []*core.Info
		if len(pos) == 1 {
			_, job, err := findJob(m, ids, jobs, pos[0])
			if err != nil {
				return err
			}
			only = append(only, job)
		}
		var cleared []*core.Info
		if slices.ContainsFunc(jobs, func(j cron.Job) bool { return j.WithoutOverlapping }) {
			if !sharedLocks(built) {
				return errors.New("the memory cache keeps the locks in the process of the app, where they end with it: this command cannot see them")
			}
			cleared, err = cron.ClearLocks(context.Background(), any(a).(cron.App), only...)
		}
		for _, cmd := range cleared {
			_, _ = fmt.Fprintf(w, "Overlap lock cleared for `%s`.\n", term.Sanitize(shortID(m, ids[cmd])))
		}
		if err == nil && len(cleared) == 0 {
			_, err = fmt.Fprintln(w, "No overlap locks found.")
		}
		return err
	})
}

func scheduleRun[S any, P interface {
	*S
	Build() error
}](o Options[S], args []string, w io.Writer) error {
	fs := flags("schedule:run")
	pos, err := parse(fs, args, w)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usage("takes one job, such as todos.Service.PurgeExpired: see schedule:list")
	}
	return withApp[S, P](o, func(a *S, built *core.Built, m *manifest.Manifest) error {
		jobs, err := appJobs(a, built)
		if err != nil {
			return err
		}
		found, job, err := findJob(m, manifest.IDs(built), jobs, pos[0])
		if err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		start := time.Now()
		if err := cron.Trigger(ctx, any(a).(cron.App), job); err != nil {
			return err
		}
		_, err = fmt.Fprintf(w, "%s: done in %s\n", term.Sanitize(manifest.ShortID(found)), time.Since(start).Round(time.Millisecond))
		return err
	})
}

// findJob returns the only job that name matches.
func findJob(m *manifest.Manifest, ids map[*core.Info]string, jobs []cron.Job, name string) (*manifest.Command, *core.Info, error) {
	byID := map[string]*core.Info{}
	for _, j := range jobs {
		byID[ids[j.Command]] = j.Command
	}
	var found []*manifest.Command
	for _, c := range m.Find(name) {
		if byID[c.ID] != nil {
			found = append(found, c)
		}
	}
	switch len(found) {
	case 0:
		return nil, nil, core.ChannelError(channel.Key{}, core.CategoryNotFound, "unknown_job", fmt.Sprintf("no scheduled job matches %q: see schedule:list", name))
	case 1:
		return found[0], byID[found[0].ID], nil
	}
	names := make([]string, len(found))
	for i, c := range found {
		names[i] = manifest.ShortID(c)
	}
	return nil, nil, core.ChannelError(channel.Key{}, core.CategoryInvalid, "ambiguous_job", fmt.Sprintf("%q matches %d jobs: %s", name, len(found), strings.Join(names, ", ")))
}

// appJobs returns the jobs of a's cron channel, none without one.
func appJobs(a any, built *core.Built) ([]cron.Job, error) {
	if !built.HasChannel(channel.Key{}, "cron") {
		return nil, nil
	}
	app, ok := a.(cron.App)
	if !ok {
		return nil, fmt.Errorf("origo: %T hides core.Core's Channel method: rename its own", a)
	}
	return cron.Jobs(app)
}

// sharedLocks reports whether other processes see the locks of the app's jobs.
func sharedLocks(built *core.Built) bool {
	return runlock.Shared != nil && runlock.Shared(built.AppContext(channel.Key{}, context.Background()))
}

func shortID(m *manifest.Manifest, id string) string {
	for _, c := range m.Commands {
		if c.ID == id {
			return manifest.ShortID(c)
		}
	}
	return id
}
