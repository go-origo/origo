// Package key is the address of the inbox and broadcast channels.
package key

import (
	"context"
	"errors"
	"strings"
)

// Key is what notification.Key returns, such as "user:42".
type Key string

// Split returns the parts of k.
func (k Key) Split() (kind, id string, err error) {
	kind, id, _ = strings.Cut(string(k), ":")
	if kind == "" || id == "" || strings.ContainsFunc(string(k), func(r rune) bool { return r < ' ' || r == 0x7f }) {
		return "", "", errors.New(`the key of the recipient must have a kind and an ID, such as "user:42"`)
	}
	return kind, id, nil
}

// Validate is called before anything is sent.
func (k Key) Validate(context.Context) error {
	_, _, err := k.Split()
	return err
}
