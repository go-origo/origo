package authe2e_test

import (
	"crypto/sha256"
	"encoding/hex"

	"golang.org/x/crypto/bcrypt"
)

// oldHash hashes password with another cost than the configuration's.
func oldHash() (string, error) {
	b, err := bcrypt.GenerateFromPassword([]byte(password), 5)
	return string(b), err
}

// fingerprint is what a session and a remember cookie keep of the password hash.
func fingerprint(hashed string) string {
	sum := sha256.Sum256([]byte(hashed))
	return hex.EncodeToString(sum[:])
}
