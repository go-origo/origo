package channel

import (
	"net/url"
	"strings"
)

// SplitFunc splits the name of a Go function, such as "example.com/app/todos.Service.Create",
// into its package and its own name: "todos" and "Create". Both are empty for a function
// literal, whose name is empty.
func SplitFunc(fn string) (pkg, name string) {
	pkg, rest, _ := strings.Cut(fn[strings.LastIndex(fn, "/")+1:], ".")
	if s, err := url.PathUnescape(pkg); err == nil { // the compiler writes yaml.v3 as yaml%2ev3
		pkg = s
	}
	return pkg, rest[strings.LastIndex(rest, ".")+1:]
}
