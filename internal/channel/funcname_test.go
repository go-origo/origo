package channel

import "testing"

func TestSplitFunc(t *testing.T) {
	for fn, want := range map[string][2]string{
		"example.com/app/todos.Create":         {"todos", "Create"},
		"example.com/app/todos.Service.Create": {"todos", "Create"},
		"gopkg.in/yaml%2ev3.Marshal":           {"yaml.v3", "Marshal"},
		"main.hello":                           {"main", "hello"},
		"":                                     {"", ""},
	} {
		if pkg, name := SplitFunc(fn); pkg != want[0] || name != want[1] {
			t.Errorf("SplitFunc(%q) = %q, %q, want %q", fn, pkg, name, want)
		}
	}
}
