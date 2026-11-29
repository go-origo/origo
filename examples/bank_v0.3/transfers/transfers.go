package transfers

import (
	"fmt"
	"net/http"

	"example.com/bank/app"
	"example.com/bank/domain"
	"example.com/bank/store"
	"github.com/gowuwu/gowuwu"
	"github.com/gowuwu/gowuwu/web"
)

const approvalLimit domain.Cents = 10_000_00

var (
	ErrFrozen            = gowuwu.Conflict("the account is frozen").With(web.Status(http.StatusLocked))
	ErrSameAccount       = gowuwu.Invalid("cannot send money to the same account")
	ErrInsufficientFunds = gowuwu.Invalid("insufficient funds").With(web.Status(http.StatusUnprocessableEntity))
)

type InsufficientFunds struct {
	Available domain.Cents `json:"available"`
	Missing   domain.Cents `json:"missing"`
}

func (InsufficientFunds) Error() string { return ErrInsufficientFunds.Error() }
func (InsufficientFunds) Unwrap() error { return ErrInsufficientFunds }

type NewTransfer struct {
	Key    string       `header:"Idempotency-Key" validate:"omitempty,uuid"`
	From   domain.ID    `validate:"required"`
	To     domain.IBAN  `validate:"required"`
	Amount domain.Cents `validate:"gt=0"`
	Note   string       `validate:"max=140"`
}

func (NewTransfer) Errors() []error {
	return []error{ErrFrozen, ErrSameAccount, InsufficientFunds{}}
}

type Sent struct {
	Status   int    `status:"201,200,202"`
	Location string `header:"Location"`
	Body     domain.Transfer
}

type Transfers struct{ db *store.DB }

func New(db *store.DB) *Transfers { return &Transfers{db: db} }

func (t *Transfers) Send(c *app.Ctx[NewTransfer]) (Sent, error) {
	if c.In.Key != "" {
		prev, seen, err := t.db.TransferByKey(c, c.In.Key)
		if err != nil {
			return Sent{}, err
		}
		if seen {
			return sent(http.StatusOK, prev), nil
		}
	}

	from, err := t.db.Account(c, c.In.From)
	if err != nil {
		return Sent{}, err
	}
	switch {
	case from.Owner != c.Ext().Customer().ID:
		return Sent{}, domain.ErrAccountNotFound
	case from.Frozen:
		return Sent{}, ErrFrozen
	case from.IBAN == c.In.To:
		return Sent{}, ErrSameAccount
	case from.Balance < c.In.Amount:
		return Sent{}, InsufficientFunds{Available: from.Balance, Missing: c.In.Amount - from.Balance}
	}

	state, status := domain.Done, http.StatusCreated
	if c.In.Amount > approvalLimit {
		state, status = domain.Pending, http.StatusAccepted
	}
	tr, err := t.db.CreateTransfer(c, store.NewTransfer{
		Key:    c.In.Key,
		From:   from.ID,
		To:     c.In.To,
		Amount: c.In.Amount,
		Note:   c.In.Note,
		State:  state,
	})
	if err != nil {
		return Sent{}, err
	}
	return sent(status, tr), nil
}

func sent(status int, tr domain.Transfer) Sent {
	return Sent{Status: status, Location: fmt.Sprintf("/transfers/%s", tr.ID), Body: tr}
}
