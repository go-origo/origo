package hash

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"reflect"

	"github.com/go-origo/origo/internal/channel"
)

// Encrypted is a model field whose database column holds ciphertext, such as the
// access token of another service. Give the column the type text, since the
// ciphertext is longer than the value, and make the field a pointer when the
// column is nullable, where nil is NULL:
//
//	type Account struct {
//		ID          int64
//		Name        string
//		GitHubToken *hash.Encrypted[string] `db:"github_token" json:"-"`
//	}
//
// origo/database encrypts the value with HASH_KEY in every write and decrypts it
// in every read. The writes of a model take the plain value too, as in
// db.Values{"github_token": token}; db.Table and db.Exec know no model, so pass
// them NewEncrypted(token), or they store the plain text. A string is encrypted as
// it is and any other type as JSON.
//
// A read tries HASH_KEY and then each of HASH_PREVIOUS_KEYS, and fails with an
// error that matches ErrDecrypt and names the column when none opens the value.
// Without HASH_KEY, reads and writes of the column fail with ErrNoKey.
//
// Two encryptions of a value differ, so the database cannot compare, sort or make
// unique what it holds: a model query with a Where on the column fails, except with
// db.IsNull and db.NotNull. db.Table knows no model and matches nothing. To find a row by a secret, store its SHA-256 in another column.
//
// The ciphertext is bound to the key and not to its row: who can write to the
// database can move a value to another row, though not read or change it.
//
// An Encrypted prints as Encrypted([redacted]) in slog and in the verbs of fmt that
// print a value, and is refused as JSON: Build fails for a command whose output has
// one without json:"-". This does not reach an unexported field, which fmt prints
// without calling its methods.
type Encrypted[T any] struct {
	// Value is the plain value.
	Value T

	previousKey bool
}

// NewEncrypted returns v as the value of an encrypted column.
func NewEncrypted[T any](v T) Encrypted[T] { return Encrypted[T]{Value: v} }

// UsesPreviousKey reports whether the value was read with one of
// HASH_PREVIOUS_KEYS. Every write uses HASH_KEY, so model.Update of this column with
// Value renews it. The previous key can go once no row needs it, soft-deleted ones
// included: read them with WithTrashed. The README of origo/database has the loop.
func (e Encrypted[T]) UsesPreviousKey() bool { return e.previousKey }

const redacted = "Encrypted([redacted])"

// Format prints Encrypted([redacted]) for the verbs that print a value. fmt never
// calls it for %p, nor for a %w in fmt.Errorf that gets no error: those two print
// the value.
func (Encrypted[T]) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, redacted) }

// LogValue logs Encrypted([redacted]).
func (Encrypted[T]) LogValue() slog.Value { return slog.StringValue(redacted) }

// MarshalJSON always fails, so that a forgotten json:"-" cannot send the secret to
// a client.
func (Encrypted[T]) MarshalJSON() ([]byte, error) {
	return nil, errors.New(`hash: an Encrypted value stays on the server: tag the field json:"-"`)
}

// Scan always fails: a scan has no ctx to take the key from. The reads of
// origo/database use DecryptColumn.
func (*Encrypted[T]) Scan(any) error {
	return errors.New("hash: an Encrypted value is read with origo/database, not with database/sql")
}

// EncryptColumn returns the text a column stores, the base64 of Encrypt. It is for
// origo/database, which calls it in each write.
func (e Encrypted[T]) EncryptColumn(ctx context.Context) (string, error) {
	h, err := module.From(ctx)
	if err != nil {
		return "", err
	}
	var plain []byte
	if v := reflect.ValueOf(&e.Value).Elem(); v.Kind() == reflect.String {
		plain = []byte(v.String())
	} else if plain, err = channel.MarshalJSON(&e.Value); err != nil {
		// The cause can quote the value.
		return "", fmt.Errorf("hash: the %s does not encode as JSON", v.Type())
	}
	sealed, err := h.encrypt(plain)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(sealed), nil
}

// DecryptColumn sets e from the text of a column, and leaves it unchanged on an
// error. It is for origo/database, which calls it in each read.
func (e *Encrypted[T]) DecryptColumn(ctx context.Context, stored string) error {
	h, err := module.From(ctx)
	if err != nil {
		return err
	}
	sealed, err := base64.StdEncoding.DecodeString(stored)
	if err != nil {
		return ErrDecrypt
	}
	plain, previous, err := h.decrypt(sealed)
	if err != nil {
		return err
	}
	var out Encrypted[T]
	if v := reflect.ValueOf(&out.Value).Elem(); v.Kind() == reflect.String {
		v.SetString(string(plain))
	} else if err := channel.UnmarshalJSON(plain, &out.Value); err != nil {
		// The cause can quote the value.
		return fmt.Errorf("hash: the value was decrypted, but it is not the JSON of a %s", v.Type())
	}
	out.previousKey = previous
	*e = out
	return nil
}
