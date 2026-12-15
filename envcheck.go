package origo

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"text/tabwriter"

	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/term"
)

// envReport is what env:check prints. It names variables and files, never values.
type envReport struct {
	OK       bool          `json:"ok"`
	Vars     []envVar      `json:"vars"`
	Example  *exampleCheck `json:"example,omitzero"`
	Problems []string      `json:"problems"`
}

type envVar struct {
	Name     string `json:"name"`
	Status   string `json:"status"` // set, empty, unset, missing or invalid
	Required bool   `json:"required"`
	Source   string `json:"source,omitzero"` // process, .env or options
}

type exampleCheck struct {
	Path string `json:"path"`
	// Undocumented lists the required variables the file leaves out.
	Undocumented []string `json:"undocumented"`
	// Unread lists the variables of the file that the configuration never read.
	Unread []string `json:"unread"`
}

// errEnvCheck makes env:check exit with status 1 once it printed its report.
var errEnvCheck = errors.New("env:check found problems")

// envCheck runs the configuration stage of o: the environment overrides, the
// modules' configuration and Configure. It starts no module and registers no route,
// so it reports every missing or invalid setting even when the app cannot build.
// Variables that only Routes, a module's Start or a command read are not listed,
// and a value a module rejects only in Start, such as a pool size of 0, shows as set.
func envCheck[S any](o Options[S], args []string, w io.Writer) error {
	fs := flags("env:check")
	asJSON := fs.Bool("json", false, "print JSON")
	example := fs.String("example", ".env.example", "compare with this file; a missing file, or \"\", skips the comparison")
	pos, err := parse(fs, args, w)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return usage("takes no arguments, got %q", pos[0])
	}
	_, env, cfgErr := configure(o)
	r := envReport{Problems: []string{}}
	var uses map[string]varUse
	r.Vars, uses, r.Problems = envVars(env, cfgErr)
	var documented map[string]string
	if *example != "" {
		documented, err = loadDotEnv(*example, true)
	}
	if s, ok := errors.AsType[*dotEnvSyntaxError](err); ok {
		r.Problems = append(r.Problems, fmt.Sprintf("%s:%d: invalid syntax", s.Source, s.Line))
	} else if err != nil {
		r.Problems = append(r.Problems, err.Error())
	} else if documented != nil {
		x := &exampleCheck{Path: *example, Undocumented: []string{}, Unread: []string{}}
		for _, v := range r.Vars {
			if _, ok := documented[v.Name]; !ok && v.Required {
				x.Undocumented = append(x.Undocumented, v.Name)
			}
		}
		for _, name := range slices.Sorted(maps.Keys(documented)) {
			if _, ok := uses[name]; !ok {
				x.Unread = append(x.Unread, name)
			}
		}
		r.Example = x
	}
	r.OK = len(r.Problems) == 0
	if *asJSON {
		b, err := channel.MarshalJSON(r)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "%s\n", b); err != nil {
			return err
		}
	} else if err := writeEnvReport(w, r); err != nil {
		return err
	}
	if !r.OK {
		return errEnvCheck
	}
	return nil
}

// envVars reports each variable the configuration read, and the problems of the
// environment and of the configuration, without any value.
func envVars(env *Env, cfgErr error) (vars []envVar, uses map[string]varUse, problems []string) {
	vars, problems = []envVar{}, []string{}
	uses = env.seen.uses()
	for _, name := range slices.Sorted(maps.Keys(uses)) {
		u := uses[name]
		v := envVar{Name: name, Required: u.required, Source: env.source(name), Status: "unset"}
		val, set := env.vars[name]
		switch {
		case u.invalid:
			v.Status = "invalid"
		case set && val != "":
			v.Status = "set"
		case u.required:
			v.Status = "missing"
		case set:
			v.Status = "empty"
		}
		if v.Status == "invalid" || v.Status == "missing" {
			problems = append(problems, fmt.Sprintf("%s is %s", name, v.Status))
		}
		vars = append(vars, v)
	}
	for _, e := range leaves(cfgErr) {
		if ve, ok := errors.AsType[*varError](e); ok {
			// A row reports it, without the value its message quotes. An error recorded
			// on Options.Env before origo read it has no row yet: add one.
			if u, ok := uses[ve.Key]; ok && (u.invalid || u.required) {
				continue
			}
			if _, ok := uses[ve.Key]; !ok {
				uses[ve.Key] = varUse{}
				vars = append(vars, envVar{Name: ve.Key, Status: ve.Status, Required: ve.Status == "missing", Source: env.source(ve.Key)})
			}
			problems = append(problems, fmt.Sprintf("%s is %s", ve.Key, ve.Status))
			continue
		}
		if s, ok := errors.AsType[*dotEnvSyntaxError](e); ok {
			problems = append(problems, fmt.Sprintf("%s:%d: invalid syntax", s.Source, s.Line))
			continue
		}
		problems = append(problems, e.Error())
	}
	return vars, uses, problems
}

func writeEnvReport(w io.Writer, r envReport) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "VARIABLE\tSTATUS\tUSE\tSOURCE")
	for _, v := range r.Vars {
		use := "optional"
		if v.Required {
			use = "required"
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", term.Sanitize(v.Name), v.Status, use, cmp.Or(v.Source, "-"))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if x := r.Example; x != nil {
		_, _ = fmt.Fprintf(w, "\n%s\n", term.Sanitize(x.Path))
		if len(x.Undocumented) == 0 && len(x.Unread) == 0 {
			_, _ = fmt.Fprintln(w, "  matches the variables the configuration reads")
		}
		for _, name := range x.Undocumented {
			_, _ = fmt.Fprintf(w, "  required but not documented: %s\n", term.Sanitize(name))
		}
		for _, name := range x.Unread {
			_, _ = fmt.Fprintf(w, "  documented but not read: %s\n", term.Sanitize(name))
		}
	}
	if len(r.Problems) > 0 {
		_, _ = fmt.Fprintln(w, "\nproblems")
		for _, p := range r.Problems {
			_, _ = fmt.Fprintf(w, "  %s\n", term.Sanitize(p))
		}
	}
	return nil
}

// leaves flattens errors.Join trees into their single errors.
func leaves(err error) []error {
	if err == nil {
		return nil
	}
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		var out []error
		for _, e := range j.Unwrap() {
			out = append(out, leaves(e)...)
		}
		return out
	}
	return []error{err}
}
