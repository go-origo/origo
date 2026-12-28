package hash

import (
	"strings"
	"testing"
)

func TestDeploy(t *testing.T) {
	set := defaults
	set.Key = "key"
	cheap := set
	cheap.Argon2.Memory, cheap.Argon2.Time = 1024, 1
	cheapBcrypt := set
	cheapBcrypt.Driver, cheapBcrypt.Bcrypt.Cost = Bcrypt, 4
	ignored := set
	ignored.Bcrypt.Cost = 4 // bcrypt is not the driver
	for _, tc := range []struct {
		name string
		cfg  Config
		want []string
	}{
		{"defaults and a key", set, nil},
		{"no key", defaults, []string{"HASH_KEY"}},
		{"cheap argon2", cheap, []string{"HASH_ARGON2_MEMORY", "HASH_ARGON2_TIME"}},
		{"cheap bcrypt", cheapBcrypt, []string{"HASH_BCRYPT_COST"}},
		{"unused driver", ignored, nil},
	} {
		got := deploy(tc.cfg)
		if len(got) != len(tc.want) {
			t.Fatalf("%s: deploy = %q, want %d warnings", tc.name, got, len(tc.want))
		}
		for i, w := range tc.want {
			if !strings.HasPrefix(got[i], w) || strings.Contains(got[i], " 1024 ") || strings.Contains(got[i], "of 4") {
				t.Errorf("%s: warning %d = %q, want %s without the configured value", tc.name, i, got[i], w)
			}
		}
	}
}
