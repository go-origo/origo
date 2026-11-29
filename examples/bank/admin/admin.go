package admin

import (
	"example.com/bank/app"
	"example.com/bank/domain"
	"example.com/bank/store"
	"github.com/gowuwu/gowuwu"
)

var ErrNotPending = gowuwu.Conflict("the transfer is not waiting for approval")

type FreezeAccount struct {
	ID     domain.ID `validate:"required"`
	Reason string    `validate:"required,max=200"`
}

type ApproveTransfer struct {
	ID domain.TransferID `validate:"required"`
}

func (ApproveTransfer) Errors() []error { return []error{ErrNotPending} }

type Admin struct{ db *store.DB }

func New(db *store.DB) *Admin { return &Admin{db: db} }

func (a *Admin) Freeze(c *app.Ctx[FreezeAccount]) (gowuwu.NoOutput, error) {
	return nil, a.db.Freeze(c, c.In.ID, c.In.Reason, c.Ext().Customer().ID)
}

func (a *Admin) Approve(c *app.Ctx[ApproveTransfer]) (domain.Transfer, error) {
	tr, err := a.db.Transfer(c, c.In.ID)
	if err != nil {
		return domain.Transfer{}, err
	}
	if tr.State != domain.Pending {
		return domain.Transfer{}, ErrNotPending
	}
	return a.db.Approve(c, tr.ID, c.Ext().Customer().ID)
}
