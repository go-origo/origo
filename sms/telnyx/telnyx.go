// Package telnyx is the Telnyx (https://telnyx.com) driver of origo/sms. It sends each text
// message with one POST /v2/messages request on net/http.
//
// Add the driver in bootstrap and select it with SMS_DRIVER=telnyx:
//
//	origo.Section[sms.Config](cfg).Drivers = []sms.Driver{telnyx.Driver}
//
//	SMS_DRIVER=telnyx
//	SMS_URL=telnyx://KEY@default
//	SMS_FROM=+15555550100
//
// KEY is an API key of the Telnyx portal. With a messaging profile, as in
// telnyx://KEY@default?profile=40017f8e-49bd-4f6a-a7a2-9c1b5d7a2f61, SMS_FROM can stay
// empty: Telnyx picks a number of the profile. An alphanumeric sender ID needs a profile too.
//
// Each request carries Message.ID as its Idempotency-Key, which Telnyx keeps for 24 hours, so
// a message of Queue that is tried again within them arrives once.
package telnyx

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"uuid"

	"github.com/go-origo/origo/sms"
	"github.com/go-origo/origo/sms/internal/provider"
)

// Name is the SMS_DRIVER value that selects the driver.
const Name = "telnyx"

// Driver connects origo/sms to Telnyx. Add it to sms.Config.Drivers.
var Driver = sms.Driver{
	Name: Name,
	Open: func(url string) (sms.Transport, error) {
		t, err := parse(url)
		if err != nil {
			return nil, err
		}
		return t, nil
	},
	Validate: func(url string) error {
		_, err := parse(url)
		return err
	},
}

var api = provider.API{
	Name:            "Telnyx",
	ErrorPage:       "https://developers.telnyx.com/docs/overview/errors/",
	CredentialCodes: []string{"10009", "10010"}, // authentication and authorization failed
	QueueFullCodes:  []string{"40318"},
	RecipientCodes:  []string{"40310"},
	RetryCodes:      []string{"10036"}, // a request with the same key is in progress
	Idempotent:      true,
	ErrorCode: func(body []byte) string {
		var answer struct {
			Errors []struct {
				Code string `json:"code"`
			} `json:"errors"`
		}
		if json.Unmarshal(body, &answer) != nil || len(answer.Errors) == 0 {
			return ""
		}
		return answer.Errors[0].Code
	},
}

type transport struct {
	base, key, profile string
}

func parse(rawURL string) (*transport, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != Name || u.User == nil || u.Host != "default" {
		return nil, errors.New("telnyx: invalid URL: use telnyx://KEY@default, with the key percent-encoded")
	}
	if _, ok := u.User.Password(); ok || strings.Trim(u.Path, "/") != "" || u.Fragment != "" {
		return nil, errors.New("telnyx: the URL takes only the key and ?profile=ID, as in telnyx://KEY@default")
	}
	key := u.User.Username()
	if key == "" || strings.ContainsFunc(key, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return nil, errors.New("telnyx: the API key in the URL is empty or malformed")
	}
	query, err := url.ParseQuery(u.RawQuery)
	profile := query.Get("profile")
	if err != nil || len(query) > 1 || len(query) == 1 && !query.Has("profile") {
		return nil, errors.New("telnyx: the URL has no other parameter than profile")
	}
	if query.Has("profile") {
		if _, err := uuid.Parse(profile); err != nil {
			return nil, errors.New("telnyx: profile in the URL must be the ID of a messaging profile, a UUID")
		}
	}
	return &transport{base: "https://api.telnyx.com", key: key, profile: profile}, nil
}

// Send delivers msg with one POST /v2/messages request.
func (t *transport) Send(ctx context.Context, msg sms.Message) error {
	if msg.From == "" && t.profile == "" {
		return &sms.Error{Kind: sms.ErrMissingFrom, Detail: "Telnyx needs a sender: set SMS_FROM, or the messaging profile with ?profile=ID in SMS_URL"}
	}
	body, err := json.Marshal(struct {
		From    string `json:"from,omitzero"`
		To      string `json:"to"`
		Text    string `json:"text"`
		Profile string `json:"messaging_profile_id,omitzero"`
	}{msg.From, msg.To, msg.Text, t.profile})
	if err != nil {
		return &sms.Error{Kind: sms.ErrInvalidMessage, Detail: "the message does not encode as JSON"}
	}
	return api.Post(ctx, t.base+"/v2/messages", http.Header{
		"Authorization":   {"Bearer " + t.key},
		"Content-Type":    {"application/json"},
		"Idempotency-Key": {msg.ID},
	}, body)
}
