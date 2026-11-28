package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"github.com/gowuwu/gowuwu/app"
)

type Hooks struct {
	db     *DB
	secret []byte
	org    string
}

func NewHooks(db *DB, secret, org string) *Hooks {
	return &Hooks{db: db, secret: []byte(secret), org: org}
}

type GitHubHook struct {
	Event     string `header:"X-GitHub-Event" validate:"required"`
	Signature string `header:"X-Hub-Signature-256" validate:"required"`
	Body      []byte `body:"raw"`
}

func (h *Hooks) GitHub(c *app.Ctx[GitHubHook]) error {
	in := c.Input
	mac := hmac.New(sha256.New, h.secret)
	mac.Write(in.Body)
	want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(want), []byte(in.Signature)) {
		return ErrBadSignature
	}
	if in.Event != "issues" {
		return nil
	}

	var ev struct {
		Action string `json:"action"`
		Issue  struct {
			Title string `json:"title"`
			URL   string `json:"html_url"`
		} `json:"issue"`
	}
	if err := json.Unmarshal(in.Body, &ev); err != nil || ev.Action != "opened" {
		return nil
	}
	_, err := h.db.Insert(c, Todo{
		Org:    h.org,
		Owner:  "github",
		Title:  ev.Issue.Title,
		Note:   ev.Issue.URL,
		Status: StatusOpen,
	})
	return err
}
