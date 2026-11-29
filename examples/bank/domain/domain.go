package domain

import (
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/gowuwu/gowuwu"
)

var (
	ErrAccountNotFound  = gowuwu.NotFound("account not found")
	ErrPayeeNotFound    = gowuwu.NotFound("no account with this IBAN")
	ErrTransferNotFound = gowuwu.NotFound("transfer not found")
	errBadIBAN          = gowuwu.Invalid("not a valid IBAN")
	errBadAmount        = gowuwu.Invalid("an amount looks like 25 or 25.50")
)

type Cents int64

func (Cents) Errors() []error { return []error{errBadAmount} }

func (c Cents) String() string {
	sign := ""
	if c < 0 {
		sign, c = "-", -c
	}
	return fmt.Sprintf("%s%d.%02d", sign, c/100, c%100)
}

func (c Cents) MarshalText() ([]byte, error) { return []byte(c.String()), nil }

func (c *Cents) UnmarshalText(b []byte) error {
	s, neg := strings.CutPrefix(string(b), "-")
	whole, frac, _ := strings.Cut(s, ".")
	if whole == "" || len(frac) > 2 || !digits(whole) || !digits(frac) {
		return errBadAmount
	}
	n, err := strconv.ParseInt(whole+frac+strings.Repeat("0", 2-len(frac)), 10, 64)
	if err != nil {
		return errBadAmount
	}
	if neg {
		n = -n
	}
	*c = Cents(n)
	return nil
}

func digits(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool { return r < '0' || r > '9' })
}

type ID string

func (ID) Errors() []error { return []error{ErrAccountNotFound} }

type TransferID string

func (TransferID) Errors() []error { return []error{ErrTransferNotFound} }

type IBAN string

func (IBAN) Errors() []error { return []error{errBadIBAN, ErrPayeeNotFound} }

func (i *IBAN) UnmarshalText(b []byte) error {
	s := strings.ToUpper(strings.ReplaceAll(string(b), " ", ""))
	if !validIBAN(s) {
		return errBadIBAN
	}
	*i = IBAN(s)
	return nil
}

func validIBAN(s string) bool {
	if len(s) < 15 || len(s) > 34 {
		return false
	}
	var digits strings.Builder
	for _, r := range s[4:] + s[:4] {
		switch {
		case r >= '0' && r <= '9':
			digits.WriteRune(r)
		case r >= 'A' && r <= 'Z':
			fmt.Fprint(&digits, int(r-'A'+10))
		default:
			return false
		}
	}
	n, _ := new(big.Int).SetString(digits.String(), 10)
	return new(big.Int).Mod(n, big.NewInt(97)).Int64() == 1
}

type State string

const (
	Done    State = "done"
	Pending State = "pending_approval"
)

type Account struct {
	ID       ID     `json:"id"`
	IBAN     IBAN   `json:"iban"`
	Name     string `json:"name"`
	Balance  Cents  `json:"balance"`
	Currency string `json:"currency"`
	Frozen   bool   `json:"frozen"`
	Owner    string `json:"-"`
	Version  int    `json:"-"`
}

type Transaction struct {
	ID     string    `json:"id"`
	At     time.Time `json:"at"`
	Amount Cents     `json:"amount"`
	Payee  string    `json:"payee"`
	Note   string    `json:"note"`
}

type Transfer struct {
	ID     TransferID `json:"id"`
	From   ID         `json:"from"`
	To     IBAN       `json:"to"`
	Amount Cents      `json:"amount"`
	Note   string     `json:"note"`
	State  State      `json:"state"`
	At     time.Time  `json:"at"`
}
