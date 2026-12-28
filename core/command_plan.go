package core

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/go-origo/origo/internal/channel"
)

type plan struct {
	s          *shared
	view       *View
	visiting   []*resolver
	command    *inputPlan
	ownerFirst *inputPlan
	owners     map[string]*inputPlan
}

func (c *Info) plan() error {
	c.viewArr = [8]*View{}
	c.extraViews = nil
	var err error
	c.input, err = c.s.compileInput(c.In, true)
	c.output = readOutputType(c.Out)
	errs := []error{err, c.output.err}
	if c.output.err == nil && c.output.Result != nil {
		errs = append(errs, checkEncrypted(c.output.Result, map[reflect.Type]bool{}))
	}
	if c.Stream && c.output.err == nil {
		errs = append(errs, c.output.checkStreamItem())
	}
	count := 1
	for _, ch := range channel.Names {
		if _, exposed := c.n.address[ch]; exposed {
			count++
		}
	}
	views := make([]View, count)
	viewIdx := 0
	for idx := -1; idx < len(channel.Names); idx++ {
		ch := ""
		if idx >= 0 {
			ch = channel.Names[idx]
			if _, exposed := c.n.address[ch]; !exposed {
				continue
			}
		}
		v := &views[viewIdx]
		viewIdx++
		v.running = Running{ch, c}
		p := &plan{
			s:       c.s,
			command: c.input,
			view:    v,
		}
		directBodyOK := c.input != nil && c.input.directJSON
		for _, n := range c.n.above() {
			for _, m := range n.middlewares {
				if m.channel != "" && m.channel != ch {
					continue
				}
				errs = append(errs, p.input(m.input), p.declare(m.errs))
				if directBodyOK && m.input != nil && m.input.channel(ch).hasNormal {
					directBodyOK = false
				}
				index := len(v.mws)
				if m.before != nil {
					if index >= len(v.befores) {
						v.befores = append(v.befores, make([][]*middleware, index+1-len(v.befores))...)
					}
					v.befores[index] = append(v.befores[index], m)
					continue
				}
				v.nexts = append(v.nexts, nextAt(index))
				v.mws = append(v.mws, m)
			}
		}
		errs = append(errs, p.input(c.input), p.declare(c.failed))
		if len(p.view.ext) == 1 {
			for r := range p.view.slots {
				p.view.singleResolver = r
			}
		}
		if len(p.view.errMap) == 1 {
			for t, e := range p.view.errMap {
				p.view.singleErrType = t
				p.view.singleErr = e
			}
		}
		if directBodyOK {
			for _, key := range p.view.ext {
				if r := c.s.resolvers[key]; r != nil && r.input != nil && r.input.channel(ch).hasNormal {
					directBodyOK = false
					break
				}
			}
		}
		p.view.directBodyOK = directBodyOK
		if ch == "http" {
			errs = append(errs, c.checkHTTP(p.view))
		}
		c.setView(ch, v)
	}
	return errors.Join(errs...)
}

func (n *node) above() (out []*node) {
	for ; n != nil; n = n.parent {
		out = append(out, n)
	}
	slices.Reverse(out)
	return out
}

func (p *plan) declare(failures []Failure) error {
	var errs []error
	for _, f := range failures {
		e, err := declare(f)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		t := reflect.TypeOf(e.Data)
		if p.view.errMap[t] != nil {
			continue
		}
		if kind, ok := e.Kind(); ok {
			if p.s.kinds == nil {
				p.s.kinds = map[Category]ErrKind{}
			}
			if other, seen := p.s.kinds[kind.Name]; seen && other != kind {
				errs = append(errs, fmt.Errorf("%v: error kind %q is defined twice, as %+v and %+v", t, kind.Name, other, kind))
				continue
			}
			p.s.kinds[kind.Name] = kind
		}
		if i := slices.IndexFunc(p.view.Errors, func(x *Error) bool { return x.Code == e.Code }); i >= 0 {
			errs = append(errs, fmt.Errorf("%v and %v have the same code %q", reflect.TypeOf(p.view.Errors[i].Data), t, e.Code))
			continue
		}
		if p.view.errMap == nil {
			p.view.errMap = map[reflect.Type]*Error{}
		}
		p.view.errMap[t] = e
		p.view.Errors = append(p.view.Errors, e)
	}
	return errors.Join(errs...)
}

func (p *plan) resolver(r *resolver) error {
	if slices.Contains(p.visiting, r) {
		var path []string
		for _, step := range p.visiting {
			path = append(path, fmt.Sprintf("%s (%v)", step.key.ext, step.key.t))
		}
		return fmt.Errorf("resolver cycle: %s -> %s (%v)", strings.Join(path, " -> "), r.key.ext, r.key.t)
	}
	if _, seen := p.view.slots[r]; seen {
		return nil
	}
	p.visiting = append(p.visiting, r)
	if p.view.slots == nil {
		p.view.slots = map[*resolver]int{}
	}
	p.view.slots[r] = len(p.view.ext)
	p.view.ext = append(p.view.ext, r.key)
	err := errors.Join(p.input(r.input), p.declare(r.errs))
	p.visiting = p.visiting[:len(p.visiting)-1]
	return err
}

func (p *plan) input(in *inputPlan) error {
	var errs []error
	if p.command != nil && in.typ != p.command.typ {
		if _, ok := p.view.copies[in.typ]; !ok {
			if copies := compileCopies(in, p.command); len(copies) > 0 || p.view.copies != nil {
				if p.view.copies == nil {
					p.view.copies = map[reflect.Type][]fieldCopy{}
				}
				p.view.copies[in.typ] = copies
			}
		}
	}
	if p.owners == nil && (p.ownerFirst != nil || len(in.resolvers) > 0) {
		p.owners = map[string]*inputPlan{}
		if p.ownerFirst != nil {
			for _, f := range p.ownerFirst.fields {
				if !f.isExt && f.Name != "" && p.owners[f.Name] == nil {
					p.owners[f.Name] = p.ownerFirst
				}
			}
		}
	} else if p.ownerFirst == nil && p.owners == nil {
		p.ownerFirst = in
	}
	for _, r := range in.resolvers {
		errs = append(errs, p.resolver(r.resolver))
	}
	for _, f := range in.fields {
		if f.isExt {
			continue
		}
		for _, ch := range channel.Names {
			kind, name, _ := channel.Tag(f.Tag, ch)
			if !outsideKind(kind) {
				continue
			}
			i := slices.IndexFunc(p.view.Outside, func(x Outside) bool {
				return x.Channel == ch && x.Kind == kind && strings.EqualFold(x.Name, name)
			})
			if i < 0 {
				p.view.Outside = append(p.view.Outside, Outside{ch, kind, name, f})
			} else if old := &p.view.Outside[i].Field; old.Type != f.Type {
				errs = append(errs, fmt.Errorf("%s %q has conflicting types %v and %v", kind, name, old.Type, f.Type))
			} else {
				old.Required = old.Required || f.Required
			}
		}
		if f.Name == "" {
			continue
		}
		if p.owners != nil {
			if owner := p.owners[f.Name]; owner == nil {
				p.owners[f.Name] = in
			} else if owner.typ != in.typ && (owner.hasInTransform || in.hasInTransform) {
				errs = append(errs, fmt.Errorf("%v and %v share JSON field %q with InTransform; use a resolver instead of sharing the field", owner.typ, in.typ, f.Name))
			}
		}
		i := slices.IndexFunc(p.view.Fields, func(x Field) bool { return strings.EqualFold(x.Name, f.Name) })
		if i < 0 {
			p.view.Fields = append(p.view.Fields, f)
			continue
		}
		old := &p.view.Fields[i]
		if old.Name != f.Name || old.Type != f.Type || slices.ContainsFunc(channel.Names, func(ch string) bool { return old.Tag.Get(ch) != f.Tag.Get(ch) }) {
			errs = append(errs, fmt.Errorf("%q is also in another input, with a different type, name or source", f.Name))
			continue
		}
		old.Required = old.Required || f.Required
		for _, r := range f.rules {
			if !slices.Contains(old.rules, r) {
				old.rules = append(slices.Clone(old.rules), r)
			}
		}
	}
	return errors.Join(errs...)
}

func (c *Info) checkHTTP(v *View) error {
	var errs []error
	params := map[string]bool{}
	for segment := range strings.SplitSeq(c.Address("http"), "/") {
		if !strings.ContainsAny(segment, "{}") {
			continue
		}
		name, _, ok := channel.PathParam(segment)
		if !ok {
			errs = append(errs, fmt.Errorf("invalid HTTP path placeholder %q", segment))
			continue
		}
		if _, exists := params[name]; exists {
			errs = append(errs, fmt.Errorf("duplicate HTTP path placeholder %q", name))
		}
		params[name] = false
	}
	for _, f := range v.Fields {
		if !f.Normal("http") {
			continue
		}
		kind, name, _ := channel.Tag(f.Tag, "http")
		if name == "" {
			name = f.Name
		}
		bound, exists := params[name]
		switch {
		case kind == "path" || kind == "" && exists:
			switch {
			case !exists:
				errs = append(errs, fmt.Errorf("HTTP path field %q has no matching {%s}", f.Name, name))
			case bound:
				errs = append(errs, fmt.Errorf("HTTP path placeholder {%s} has more than one field", name))
			case !f.Textual():
				errs = append(errs, fmt.Errorf("HTTP path field %q must be textual", f.Name))
			default:
				params[name] = true
			}
		case kind == "query" && !f.Textual():
			errs = append(errs, fmt.Errorf("HTTP query field %q must be textual", f.Name))
		case kind == "body":
			switch method := c.Method("http"); method {
			case "GET", "DELETE", "HEAD", "OPTIONS":
				errs = append(errs, fmt.Errorf("HTTP %s cannot use a body field %q", method, f.Name))
			}
		case kind == "" && !f.Textual():
			switch method := c.Method("http"); method {
			case "GET", "DELETE", "HEAD", "OPTIONS":
				errs = append(errs, fmt.Errorf("HTTP %s query field %q must be textual", method, f.Name))
			}
		}
	}
	if c.rawHTTP == nil {
		for name, bound := range params {
			if !bound {
				errs = append(errs, fmt.Errorf("HTTP path placeholder {%s} has no matching input field", name))
			}
		}
	}
	for _, e := range v.Errors {
		for _, f := range e.Body() {
			switch f.Name {
			case "type", "title", "status", "code", "detail", "errors", "instance":
				errs = append(errs, fmt.Errorf("HTTP error %q uses reserved field %q", e.Code, f.Name))
			}
		}
	}
	return errors.Join(errs...)
}
