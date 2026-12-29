package scaffold

import "testing"

func TestFindGroup(t *testing.T) {
	for name, c := range map[string]struct {
		with  []string
		group string // in place of the one origo new writes
		want  Group
	}{
		"new app":          {want: apiGroup},
		"another prefix":   {group: `api := a.Timeout(5).HTTP("/v2").Branch()`, want: Group{Name: "api", Prefix: "/v2"}},
		"older app":        {group: "api := a"},
		"app without HTTP": {with: []string{"cli"}},
	} {
		t.Run(name, func(t *testing.T) {
			dir, _ := newApp(t, c.with...)
			if c.group != "" {
				rewrite(t, dir, "routes/routes.go", `api := a.HTTP("/api").Branch()`, c.group)
			}
			if got := findGroup(dir); got != c.want {
				t.Errorf("findGroup = %+v, want %+v", got, c.want)
			}
		})
	}
}
