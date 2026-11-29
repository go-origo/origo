package consents

import (
	"example.com/bank/app"
	"example.com/bank/store"
	"github.com/gowuwu/gowuwu"
)

var ErrBadState = gowuwu.Invalid("the consent request expired or was tampered with")

type Callback struct {
	Code  string `validate:"required"`
	State string `validate:"required"`
}

func (Callback) Errors() []error { return []error{ErrBadState} }

type Linked struct {
	Status   int    `status:"303"`
	Location string `header:"Location"`
}

type Consents struct {
	db       *store.DB
	frontend string
}

func New(db *store.DB, frontend string) *Consents {
	return &Consents{db: db, frontend: frontend}
}

func (k *Consents) Callback(c *app.Ctx[Callback]) (Linked, error) {
	consent, err := k.db.ConsumeConsent(c, c.In.State, c.In.Code)
	if err != nil {
		return Linked{}, err
	}
	return Linked{Location: k.frontend + "/accounts/linked/" + consent.ID}, nil
}
