package accounts

import (
	"bytes"
	"cmp"
	"context"
	"encoding/csv"
	"fmt"
	"time"

	"example.com/bank/app"
	"example.com/bank/domain"
	"example.com/bank/session"
	"example.com/bank/store"
	"github.com/gowuwu/gowuwu"
)

var ErrNotEmpty = gowuwu.Conflict("move the balance out before closing the account")

type AccountID struct {
	ID domain.ID `validate:"required"`
}

type OpenAccount struct {
	Name     string `validate:"required,max=40"`
	Currency string `validate:"required,oneof=EUR USD CHF"`
}

type Opened struct {
	Status   int    `status:"201"`
	Location string `header:"Location"`
	Body     domain.Account
}

type AccountOut struct {
	ETag string `header:"ETag"`
	Body domain.Account
}

type HistoryQuery struct {
	AccountID
	From   time.Time
	To     time.Time
	Cursor string
	Limit  int `validate:"omitempty,max=100"`
}

type Page struct {
	Link string `header:"Link"`
	Body []domain.Transaction
}

type StatementQuery struct {
	AccountID
	Month string `validate:"required,datetime=2006-01"`
}

type Statement struct {
	ContentType string `header:"Content-Type" default:"text/csv"`
	Disposition string `header:"Content-Disposition"`
	Body        []byte
}

type CloseAccount struct {
	AccountID
}

func (CloseAccount) Errors() []error { return []error{ErrNotEmpty} }

type Accounts struct{ db *store.DB }

func New(db *store.DB) *Accounts { return &Accounts{db: db} }

func (a *Accounts) List(c *app.Ctx[gowuwu.NoInput]) ([]domain.Account, error) {
	return a.db.Accounts(c, c.Ext().Customer().ID)
}

func (a *Accounts) Open(c *app.Ctx[OpenAccount]) (Opened, error) {
	acc, err := a.db.OpenAccount(c, c.Ext().Customer().ID, c.In.Name, c.In.Currency)
	if err != nil {
		return Opened{}, err
	}
	return Opened{Location: fmt.Sprintf("/accounts/%s", acc.ID), Body: acc}, nil
}

func (a *Accounts) Get(c *app.Ctx[AccountID]) (AccountOut, error) {
	acc, err := a.own(c, c.In.ID)
	if err != nil {
		return AccountOut{}, err
	}
	return AccountOut{ETag: fmt.Sprintf(`"%d"`, acc.Version), Body: acc}, nil
}

func (a *Accounts) History(c *app.Ctx[HistoryQuery]) (Page, error) {
	if _, err := a.own(c, c.In.ID); err != nil {
		return Page{}, err
	}
	txs, next, err := a.db.Transactions(c, c.In.ID, c.In.From, c.In.To, c.In.Cursor, cmp.Or(c.In.Limit, 50))
	if err != nil {
		return Page{}, err
	}
	page := Page{Body: txs}
	if next != "" {
		page.Link = fmt.Sprintf(`</accounts/%s/transactions?cursor=%s>; rel="next"`, c.In.ID, next)
	}
	return page, nil
}

func (a *Accounts) Statement(c *app.Ctx[StatementQuery]) (Statement, error) {
	if _, err := a.own(c, c.In.ID); err != nil {
		return Statement{}, err
	}
	txs, err := a.db.Month(c, c.In.ID, c.In.Month)
	if err != nil {
		return Statement{}, err
	}
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	w.Write([]string{"date", "payee", "note", "amount"})
	for _, t := range txs {
		w.Write([]string{t.At.Format(time.DateOnly), t.Payee, t.Note, t.Amount.String()})
	}
	w.Flush()
	return Statement{
		Disposition: fmt.Sprintf(`attachment; filename="%s-%s.csv"`, c.In.ID, c.In.Month),
		Body:        buf.Bytes(),
	}, w.Error()
}

func (a *Accounts) Watch(c *app.Ctx[AccountID]) (gowuwu.Stream[domain.Transaction], error) {
	if _, err := a.own(c, c.In.ID); err != nil {
		return nil, err
	}
	return a.db.Follow(c, c.In.ID), nil
}

func (a *Accounts) Close(c *app.Ctx[CloseAccount]) (gowuwu.NoOutput, error) {
	acc, err := a.own(c, c.In.ID)
	if err != nil {
		return nil, err
	}
	if acc.Balance != 0 {
		return nil, ErrNotEmpty
	}
	return nil, a.db.CloseAccount(c, acc.ID)
}

func (a *Accounts) own(ctx context.Context, id domain.ID) (domain.Account, error) {
	acc, err := a.db.Account(ctx, id)
	if err != nil {
		return domain.Account{}, err
	}
	if acc.Owner != session.Current(ctx).ID {
		return domain.Account{}, domain.ErrAccountNotFound
	}
	return acc, nil
}
