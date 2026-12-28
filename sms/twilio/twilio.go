// Package twilio is the Twilio (https://www.twilio.com) driver of origo/sms. It sends each
// text message with one request to the Messages resource on net/http.
//
// Add the driver in bootstrap and select it with SMS_DRIVER=twilio:
//
//	origo.Section[sms.Config](cfg).Drivers = []sms.Driver{twilio.Driver}
//
//	SMS_DRIVER=twilio
//	SMS_URL=twilio://ACCOUNT_SID:AUTH_TOKEN@default
//	SMS_FROM=+15555550100
//
// An API key, which can be revoked on its own, goes with the account it belongs to:
// twilio://API_KEY_SID:SECRET@ACCOUNT_SID. With ?messaging_service=MG... at the end of either,
// SMS_FROM can stay empty: Twilio picks a number of the messaging service. A From set then
// must be one of its senders.
//
// Twilio has no idempotency key. When a request was sent and its answer is lost, or is an HTTP
// 5xx other than 503, the message may be on its way, so the error matches sms.ErrUnconfirmed
// and is Permanent: origo/queue does not send the message again, and it is lost if Twilio did
// not accept it.
package twilio

import (
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/go-origo/origo/sms"
	"github.com/go-origo/origo/sms/internal/provider"
)

// Name is the SMS_DRIVER value that selects the driver.
const Name = "twilio"

// Driver connects origo/sms to Twilio. Add it to sms.Config.Drivers.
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
	Name:            "Twilio",
	ErrorPage:       "https://www.twilio.com/docs/errors/",
	CredentialCodes: []string{"20003"},
	QueueFullCodes:  []string{"21611"},
	RecipientCodes:  []string{"21211", "21614"}, // not a valid number, not a mobile number
	ErrorCode: func(body []byte) string {
		var answer struct {
			Code jsontext.Value `json:"code"`
		}
		if json.Unmarshal(body, &answer) != nil {
			return ""
		}
		return string(answer.Code)
	},
}

type transport struct {
	base, account, user, password, service string
}

var (
	accountSID = regexp.MustCompile(`^AC[0-9a-fA-F]{32}$`)
	keySID     = regexp.MustCompile(`^SK[0-9a-fA-F]{32}$`)
	serviceSID = regexp.MustCompile(`^MG[0-9a-fA-F]{32}$`)
)

func parse(rawURL string) (*transport, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != Name || u.User == nil || strings.Trim(u.Path, "/") != "" || u.Fragment != "" {
		return nil, errors.New("twilio: invalid URL: use twilio://ACCOUNT_SID:AUTH_TOKEN@default or twilio://API_KEY_SID:SECRET@ACCOUNT_SID, with the secret percent-encoded")
	}
	t := &transport{base: "https://api.twilio.com", account: u.Host, user: u.User.Username()}
	t.password, _ = u.User.Password()
	if u.Host == "default" {
		t.account = t.user
		if !accountSID.MatchString(t.user) {
			return nil, errors.New("twilio: before @default the URL needs an account SID, AC and 32 hexadecimal digits; an API key goes as twilio://API_KEY_SID:SECRET@ACCOUNT_SID")
		}
	} else if !accountSID.MatchString(t.account) || !keySID.MatchString(t.user) {
		return nil, errors.New("twilio: the URL needs an API key SID, SK and 32 hexadecimal digits, and after the @ an account SID, AC and 32 hexadecimal digits")
	}
	if t.password == "" {
		return nil, errors.New("twilio: the URL has no auth token or API key secret")
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(query) > 1 || len(query) == 1 && !query.Has("messaging_service") {
		return nil, errors.New("twilio: the URL has no other parameter than messaging_service")
	}
	if query.Has("messaging_service") {
		t.service = query.Get("messaging_service")
		if !serviceSID.MatchString(t.service) {
			return nil, errors.New("twilio: messaging_service in the URL must be MG and 32 hexadecimal digits")
		}
	}
	return t, nil
}

// Send delivers msg with one POST request to the Messages resource.
func (t *transport) Send(ctx context.Context, msg sms.Message) error {
	if msg.From == "" && t.service == "" {
		return &sms.Error{Kind: sms.ErrMissingFrom, Detail: "Twilio needs a sender: set SMS_FROM, or the messaging service with ?messaging_service=MG... in SMS_URL"}
	}
	form := url.Values{"To": {msg.To}, "Body": {msg.Text}}
	if msg.From != "" {
		form.Set("From", msg.From)
	}
	if t.service != "" {
		form.Set("MessagingServiceSid", t.service)
	}
	return api.Post(ctx, t.base+"/2010-04-01/Accounts/"+t.account+"/Messages.json", http.Header{
		"Authorization": {"Basic " + base64.StdEncoding.EncodeToString([]byte(t.user+":"+t.password))},
		"Content-Type":  {"application/x-www-form-urlencoded"},
	}, []byte(form.Encode()))
}
