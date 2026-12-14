package hash

import "testing"

// FuzzCheck feeds stored hashes from an untrusted database row to Check; it must
// never panic or allocate the unbounded memory a crafted m= value asks for.
func FuzzCheck(f *testing.F) {
	f.Add("$argon2id$v=19$m=64,t=1,p=1$c2FsdHNhbHQ$a2V5a2V5a2V5")
	f.Add("$2a$04$abcdefghijklmnopqrstuuJ6M6vZ1pD6c1o3v8x8eGQf7oM3uQ1zW")
	f.Add("$argon2id$v=19$m=4194305,t=1,p=1$c2FsdA$a2V5")
	f.Fuzz(func(t *testing.T, hashed string) {
		p, _, _, err := parseArgon2(hashed)
		if err == nil && (p.memory > maxArgon2Memory || p.time == 0 || p.threads == 0) {
			t.Fatalf("parseArgon2 accepted %+v", p)
		}
		if err == nil && (p.time > 4 || p.memory > 1<<16) {
			return // valid but slow to check
		}
		_, _ = check("pw", hashed)
	})
}
