package channel

import (
	"context"
	"reflect"
)

// Encrypted is a column value that is stored encrypted, as a pointer to
// hash.Encrypted is: a struct whose Value field holds the plain value. database
// and core find it by its methods, so neither imports hash. The errors of its
// methods never quote the value.
type Encrypted interface {
	// EncryptColumn returns the text to store. The struct itself has it too.
	EncryptColumn(ctx context.Context) (string, error)
	// DecryptColumn sets the value from the stored text.
	DecryptColumn(ctx context.Context, stored string) error
}

var encryptedT = reflect.TypeFor[Encrypted]()

// IsEncrypted reports whether a pointer to t is an Encrypted.
func IsEncrypted(t reflect.Type) bool {
	if t.Kind() != reflect.Struct || !reflect.PointerTo(t).Implements(encryptedT) {
		return false
	}
	_, ok := t.FieldByName("Value")
	return ok
}
