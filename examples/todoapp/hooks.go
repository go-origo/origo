package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"unicode/utf8"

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
	Signature string `header:"X-Hub-Signature-256"`
	Body      []byte `body:"raw"`
}

func (h *Hooks) GitHub(c *app.Ctx[GitHubHook]) error {
	in := c.Input
	if len(h.secret) == 0 || in.Signature == "" {
		return ErrBadSignature
	}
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
	if err := json.Unmarshal(in.Body, &ev); err != nil {
		return ErrBadPayload.Detail("invalid JSON: %v", err)
	}
	if ev.Action != "opened" {
		return nil
	}

	org, ok := h.db.Org(c, h.org)
	if !ok || org.Suspended {
		return ErrOrgSuspended
	}

	title := trimRunes(strings.TrimSpace(ev.Issue.Title), 200)
	if title == "" {
		return ErrBadPayload.Detail("issue title is required")
	}
	note := trimRunes(strings.TrimSpace(ev.Issue.URL), 2000)

	max := org.Plan.MaxTodos()
	_, ok, err := h.db.InsertIfUnderLimit(c, max, Todo{
		Org:    org.ID,
		Owner:  "github",
		Title:  title,
		Note:   note,
		Status: StatusOpen,
	})
	if err != nil {
		return err
	}
	if !ok {
		return ErrTooMany.With(Quota{Max: max})
	}
	return nil
}

func trimRunes(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	var b strings.Builder
	n := 0
	for _, r := range s {
		if n >= max {
			break
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}
