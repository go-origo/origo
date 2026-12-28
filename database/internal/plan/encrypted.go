package plan

import (
	"context"
	"reflect"
	"slices"

	"github.com/go-origo/origo/internal/channel"
)

// encryptArgs returns args with each hash.Encrypted as the ciphertext to store,
// and a nil pointer to one as NULL. It never changes args, which can be the
// caller's.
func encryptArgs(ctx context.Context, args []any) ([]any, error) {
	out := args
	for i, v := range args {
		e, ok := v.(interface {
			EncryptColumn(ctx context.Context) (string, error)
		})
		if !ok {
			continue
		}
		if &out[0] == &args[0] {
			out = slices.Clone(args)
		}
		if rv := reflect.ValueOf(v); rv.Kind() == reflect.Pointer && rv.IsNil() {
			out[i] = nil
			continue
		}
		stored, err := e.EncryptColumn(ctx)
		if err != nil {
			return nil, &Error{Clause: "encrypt", Detail: err.Error(), cause: err}
		}
		out[i] = stored
	}
	return out, nil
}

// encryptedColumn decrypts a column into v, a hash.Encrypted or a pointer to
// one, which NULL sets to nil.
type encryptedColumn struct {
	ctx  context.Context
	v    reflect.Value
	name string
}

func (c encryptedColumn) Scan(src any) error {
	fail := func(detail string, cause error) error {
		return &Error{Clause: "scan", Name: c.name, Detail: detail, cause: cause}
	}
	ptr := c.v.Kind() == reflect.Pointer
	var stored string
	switch s := src.(type) {
	case nil:
		if !ptr {
			return fail("the column is NULL: declare the field as a *"+c.v.Type().String(), nil)
		}
		c.v.SetZero()
		return nil
	case string:
		stored = s
	case []byte:
		stored = string(s)
	default:
		return fail("an encrypted column must be text", nil)
	}
	t := c.v.Type()
	if ptr {
		t = t.Elem()
	}
	dst := reflect.New(t)
	if err := dst.Interface().(channel.Encrypted).DecryptColumn(c.ctx, stored); err != nil {
		return fail(err.Error(), err)
	}
	if ptr {
		c.v.Set(dst)
	} else {
		c.v.Set(dst.Elem())
	}
	return nil
}
