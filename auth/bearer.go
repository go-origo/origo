package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash/crc32"
	"math"
	"strings"
)

// A token is the prefix, the scrambled ID, the secret and a checksum of the two, as in
// Laravel for Go.
const (
	base62         = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	idLength       = 11
	secretLength   = 40
	checksumLength = 8
)

// newTokenSecret returns 200 random bits.
func newTokenSecret() string { return (rand.Text() + rand.Text())[:secretLength] }

func tokenDigest(prefix, secret string) string {
	digest := sha256.Sum256([]byte(prefix + secret))
	return hex.EncodeToString(digest[:])
}

// formatToken builds the token a client sends. Its checksum lets secret scanners discard
// false positives, and refuses a mistyped token without a query; only the digest
// authenticates.
func formatToken(prefix string, id int64, secret string) string {
	var digits [idLength]byte
	n := scramble(uint64(id)) //nolint:gosec // G115: parseToken converts it back
	for i := len(digits) - 1; i >= 0; i-- {
		digits[i] = base62[n%62]
		n /= 62
	}
	body := string(digits[:]) + secret
	return prefix + body + checksum(body)
}

func checksum(body string) string { return fmt.Sprintf("%08x", crc32.ChecksumIEEE([]byte(body))) }

// parseToken returns the ID and the digest of a token, or 0 for what is not one. It reads
// from the right, so changing the prefix does not end the tokens issued before.
func parseToken(value string) (id int64, digest string) {
	start := len(value) - idLength - secretLength - checksumLength
	if start < 0 {
		return 0, ""
	}
	prefix, body, sum := value[:start], value[start:len(value)-checksumLength], value[len(value)-checksumLength:]
	if sum != checksum(body) {
		return 0, ""
	}
	var n uint64
	for i := range len(body) {
		digit := strings.IndexByte(base62, body[i])
		if digit < 0 {
			return 0, ""
		}
		if i < idLength {
			d := uint64(digit)
			if n > (math.MaxUint64-d)/62 {
				return 0, ""
			}
			n = n*62 + d
		}
	}
	id = int64(unscramble(n)) //nolint:gosec // G115: a negative one is refused
	if id <= 0 {
		return 0, ""
	}
	return id, tokenDigest(prefix, body[idLength:])
}

// scramble is the reversible finalizer of MurmurHash3. It keeps consecutive IDs from
// looking alike.
func scramble(n uint64) uint64 {
	n = (n ^ (n >> 33)) * 0xff51afd7ed558ccd
	n = (n ^ (n >> 33)) * 0xc4ceb9fe1a85ec53
	return n ^ (n >> 33)
}

func unscramble(n uint64) uint64 {
	n = (n ^ (n >> 33)) * 0x9cb4b2f8129337db
	n = (n ^ (n >> 33)) * 0x4f74430c22a54005
	return n ^ (n >> 33)
}

// credential returns the token of an Authorization header, or "" for another scheme.
func credential(header string) string {
	scheme, token, _ := strings.Cut(header, " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}

// bearerChallenge builds the WWW-Authenticate header of RFC 6750, with an optional error code and
// the scopes a command needs. It leaves the scopes out when one can't be written there.
func bearerChallenge(code string, scopes []string) string {
	var params []string
	if code != "" {
		params = append(params, `error="`+code+`"`)
	}
	if len(scopes) > 0 && nameable(scopes) {
		params = append(params, `scope="`+strings.Join(scopes, " ")+`"`)
	}
	if len(params) == 0 {
		return "Bearer"
	}
	return "Bearer " + strings.Join(params, ", ")
}

func nameable(scopes []string) bool {
	for _, s := range scopes {
		if s == "" || strings.ContainsFunc(s, func(r rune) bool { return r < 0x21 || r > 0x7e || r == '"' || r == '\\' }) {
			return false
		}
	}
	return true
}
