// Package money teaches gowuwu a custom textual Money type and a positive validation rule.
package money

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/gowuwu/gowuwu"
)

// Money represents a non-negative currency amount formatted as "10.50".
type Money struct{ cents int }

// MarshalText formats Money as euros.cents.
func (m Money) MarshalText() ([]byte, error) {
	return fmt.Appendf(nil, "%d.%02d", m.cents/100, m.cents%100), nil
}

// UnmarshalText parses Money from euros.cents.
func (m *Money) UnmarshalText(b []byte) error {
	euros, cents, ok := strings.Cut(string(b), ".")
	e, err := strconv.ParseUint(euros, 10, 31)
	c, err2 := strconv.ParseUint(cents, 10, 31)
	if !ok || len(cents) != 2 || err != nil || err2 != nil || c >= 100 {
		return errors.New("must look like 10.50")
	}
	m.cents = int(e*100 + c)
	return nil
}

// Support registers Money schema and validation rules with gowuwu.
type Support[S any] struct{ gowuwu.Ext[S] }

// Setup registers the Money OpenAPI schema and "positive" validation rule.
func (*Support[S]) Setup(app *gowuwu.App) error {
	app.Type[Money](gowuwu.Schema{Type: "string", Example: "10.50"})
	app.Rule("positive", func(m Money, _ string) error {
		if m.cents == 0 {
			return errors.New("must be more than 0.00")
		}
		return nil
	})
	return nil
}
