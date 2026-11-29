package gowuwu

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"runtime"
	"strings"
	"unsafe"
)

// This file is the only one that uses unsafe. It answers one question for Call: is this
// function certainly one that was added? If it can't tell, the answer is no, and nothing runs.
//
// A func value points to its code, followed by what it captured. Go doesn't document this, so
// layoutKnown checks it when the program starts. Two func values are the same function when:
//
//   - they are the same pointer. This covers ordinary functions and any function kept in a
//     variable, and relies on nothing that comes after the pointer; or
//   - both are method values of one pointer method, and captured the same receiver.
type funcPtr = unsafe.Pointer

func pointerTo[F any](f F) funcPtr { return *(*funcPtr)(unsafe.Pointer(&f)) } // F is a func type

func codeOf(f funcPtr) uintptr { return *(*uintptr)(f) }

// receiverOf is valid only if isPointerMethod(f). Other functions may capture nothing.
func receiverOf(f funcPtr) unsafe.Pointer { return (*[2]unsafe.Pointer)(f)[1] }

// pointerMethod doesn't match a method of a generic type made in generic code, because the
// compiler wraps it in a closure.
var pointerMethod = regexp.MustCompile(`\.\(\*[\pL_][\pL\pN_]*(\[\.\.\.\])?\)\.[\pL_][\pL\pN_]*-fm$`)

func isPointerMethod(f funcPtr) bool { return pointerMethod.MatchString(funcName(f)) }

func funcName(f funcPtr) string {
	if fn := runtime.FuncForPC(codeOf(f)); fn != nil {
		return fn.Name()
	}
	return "this function"
}

// isFunc reports whether f is certainly the function that was added.
func (c *Command) isFunc(f funcPtr) bool {
	return c.fn == f || c.method && codeOf(c.fn) == codeOf(f) && receiverOf(c.fn) == receiverOf(f)
}

type probe struct{ n int }

func (p *probe) method() { p.n++ }

var layoutKnown = runtime.Compiler == "gc" && func() bool {
	p, q := new(probe), new(probe)
	f, g := pointerTo(p.method), pointerTo(q.method)
	return isPointerMethod(f) && codeOf(f) == codeOf(g) &&
		receiverOf(f) == unsafe.Pointer(p) && receiverOf(g) == unsafe.Pointer(q)
}()

// lookup finds the one command, at n or below, that was added with f.
func (n *node) lookup(f funcPtr) (*Command, error) {
	if f == nil {
		return nil, errors.New("gowuwu: the command is nil")
	}
	var here, elsewhere, similar []*Command
	for _, c := range n.core.byCode[codeOf(f)] {
		switch {
		case !c.isFunc(f):
			similar = append(similar, c)
		case !c.node.below(n):
			elsewhere = append(elsewhere, c)
		default:
			here = append(here, c)
		}
	}
	if len(here) == 1 {
		return here[0], nil
	}
	name := strings.TrimSuffix(path.Base(funcName(f)), "-fm")
	switch {
	case len(here) > 1:
		return nil, fmt.Errorf("gowuwu: %s is added at %s and at %s, and their rules may differ: use Call on the group of one, or on what its Add returned",
			name, here[0].At, here[1].At)
	case elsewhere != nil:
		return nil, fmt.Errorf("gowuwu: %s is added at %s, outside the place where Call was used", name, elsewhere[0].At)
	case similar != nil && isPointerMethod(f) && !layoutKnown:
		return nil, fmt.Errorf("gowuwu: this version of Go isn't supported yet, so Call can't recognise %s, added at %s: keep it in a variable, and give that to both Add and Call",
			name, similar[0].At)
	case similar != nil && isPointerMethod(f):
		return nil, fmt.Errorf("gowuwu: this instance of %s isn't added: the one added at %s is another", name, similar[0].At)
	case similar != nil:
		return nil, fmt.Errorf("gowuwu: Go can't tell if this %s is the one added at %s: use a pointer receiver, or keep the function in a variable and give it to both Add and Call",
			name, similar[0].At)
	}
	return nil, fmt.Errorf("gowuwu: %s isn't added to this app: use Add first, and call the method on the same value, not through an interface", name)
}
