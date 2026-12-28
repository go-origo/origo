package webhooke2e

import (
	"slices"
	"testing"

	"github.com/go-origo/origo/database/dbtest"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/webhook"
	"github.com/go-origo/origo/webhook/webhooktest"
)

// With QUEUE_DRIVER=sync the attempts run one after the other, inside Send.
func TestSyncDriver(t *testing.T) {
	o, d := dbtest.Isolate(t, options(map[string]string{"QUEUE_DRIVER": "sync"}))
	e := &env{t: t, d: d, Client: origotest.New(t, o)}
	e.must(webhook.CreateTables)
	r, ep := e.receiver(500, 503, 200)
	e.send(1)
	if got := r.Received(); len(got) != 3 || slices.ContainsFunc(got, func(m webhooktest.Received) bool { return m.ID != got[0].ID }) {
		t.Errorf("received %+v, want one message three times", got)
	}
	if got := e.log(ep.ID); len(got) != 1 || got[0].Status != webhook.Succeeded || got[0].Attempts != 3 {
		t.Errorf("logged %+v", got)
	}
}
