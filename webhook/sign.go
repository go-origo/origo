package webhook

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	headerID        = "webhook-id"
	headerTimestamp = "webhook-timestamp"
	headerSignature = "webhook-signature"

	secretPrefix = "whsec_"
	// tolerance is how old, or how far in the future, a message may be for Verify.
	tolerance = 5 * time.Minute
)

func newSecret() string {
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	return secretPrefix + base64.StdEncoding.EncodeToString(key)
}

func keyOf(secret string) ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, secretPrefix))
	if err != nil || len(key) == 0 {
		return nil, errors.New("webhook: the secret must be whsec_ and base64 text")
	}
	return key, nil
}

func signature(key []byte, id, timestamp string, body []byte) []byte {
	h := hmac.New(sha256.New, key)
	_, _ = h.Write([]byte(id + "." + timestamp + "."))
	_, _ = h.Write(body)
	return h.Sum(nil)
}

// sign sets the headers of a message, with a signature for each secret.
func sign(h http.Header, id string, at time.Time, body []byte, secrets ...string) error {
	timestamp := strconv.FormatInt(at.Unix(), 10)
	signatures := make([]string, len(secrets))
	for i, s := range secrets {
		key, err := keyOf(s)
		if err != nil {
			return err
		}
		signatures[i] = "v1," + base64.StdEncoding.EncodeToString(signature(key, id, timestamp, body))
	}
	h.Set(headerID, id)
	h.Set(headerTimestamp, timestamp)
	h.Set(headerSignature, strings.Join(signatures, " "))
	return nil
}

// Verify checks a message that this package, or another sender that follows the Standard
// Webhooks specification, sent with secret: use it in the program that receives it, and
// refuse the request when it returns an error. body is the request body as it came, before
// any decoding. A message more than 5 minutes old is refused, so that nobody can replay it
// later. Within them the webhook-id header, the same in every attempt, tells a repeated one.
//
//	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
//	if err != nil || webhook.Verify(secret, r.Header, body) != nil {
//		w.WriteHeader(http.StatusUnauthorized)
//		return
//	}
func Verify(secret string, header http.Header, body []byte) error {
	key, err := keyOf(secret)
	if err != nil {
		return err
	}
	id, timestamp := header.Get(headerID), header.Get(headerTimestamp)
	if id == "" {
		return errors.New("webhook: the webhook-id header is missing")
	}
	seconds, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return errors.New("webhook: the webhook-timestamp header is missing or invalid")
	}
	if now := time.Now(); seconds < now.Add(-tolerance).Unix() || seconds > now.Add(tolerance).Unix() {
		return errors.New("webhook: the message is too old or from the future")
	}
	want := signature(key, id, timestamp, body)
	for one := range strings.FieldsSeq(header.Get(headerSignature)) {
		version, encoded, _ := strings.Cut(one, ",")
		if got, err := base64.StdEncoding.DecodeString(encoded); version == "v1" && err == nil && hmac.Equal(got, want) {
			return nil
		}
	}
	return errors.New("webhook: no signature matches the secret")
}
