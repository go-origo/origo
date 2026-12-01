// Package money teaches gowuwu a type and a validation rule. It adds nothing to the chain.
package money

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/gowuwu/gowuwu"
)

// Money is written as "10.50".
type Money struct{ cents int }

func (m Money) MarshalText() ([]byte, error) {
	return fmt.Appendf(nil, "%d.%02d", m.cents/100, m.cents%100), nil
}

func (m *Money) UnmarshalText(b []byte) error {
	euros, cents, ok := strings.Cut(string(b), ".")
	e, err := strconv.ParseUint(euros, 10, 31)
	c, err2 := strconv.ParseUint(cents, 10, 31)
	if !ok || len(cents) != 2 || err != nil || err2 != nil {
		return errors.New("must look like 10.50")
	}
	m.cents = int(e*100 + c)
	return nil
}

// Support is the extension.
type Support[S any] struct{ gowuwu.Ext[S] }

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
