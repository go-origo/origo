package stripe

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-origo/origo/billing"
)

// tolerance is how far the time of a signature may be from now, before or after.
const tolerance = 5 * time.Minute

// Webhook implements billing.Provider. It reads only what every API version has, since the
// version of an event is that of its endpoint.
func (p *provider) Webhook(header http.Header, body []byte, now time.Time) (billing.Event, error) {
	if err := p.verify(header.Get("Stripe-Signature"), body, now); err != nil {
		return billing.Event{}, err
	}
	var e struct {
		ID   string `json:"id"`
		Type string `json:"type"`
		Data struct {
			Object jsontext.Value `json:"object"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &e); err != nil {
		return billing.Event{}, errors.New("stripe: the event is not the expected JSON")
	}
	event := billing.Event{ID: e.ID, Type: e.Type, CustomerID: customerOf(e.Data.Object), Payload: body}
	switch e.Type {
	case "checkout.session.completed", "checkout.session.async_payment_succeeded":
		var err error
		if event.Checkout, err = completed(e.Data.Object); err != nil {
			return billing.Event{}, err
		}
	}
	return event, nil
}

// verify checks that one of the signatures in header is that of one of the secrets.
func (p *provider) verify(header string, body []byte, now time.Time) error {
	var at string
	var signatures [][]byte
	for entry := range strings.SplitSeq(header, ",") {
		switch name, value, _ := strings.Cut(strings.TrimSpace(entry), "="); name {
		case "t":
			at = value
		case "v1": // v0 and the others prove nothing
			if s, err := hex.DecodeString(value); err == nil {
				signatures = append(signatures, s)
			}
		}
	}
	if at == "" || len(signatures) == 0 {
		return errors.New("stripe: the webhook has no Stripe-Signature")
	}
	valid := false
	for _, secret := range p.secrets {
		want := sign(secret, at, body)
		for _, s := range signatures {
			valid = hmac.Equal(s, want) || valid
		}
	}
	if !valid {
		return errors.New("stripe: the signature is not that of a secret in BILLING_WEBHOOK_SECRET")
	}
	sent, err := strconv.ParseInt(at, 10, 64)
	if err != nil || now.Sub(time.Unix(sent, 0)).Abs() > tolerance {
		return errors.New("stripe: the signature is not of the last 5 minutes")
	}
	return nil
}

func sign(secret []byte, at string, body []byte) []byte {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(at + "."))
	mac.Write(body)
	return mac.Sum(nil)
}

// customerOf returns the customer that object is or belongs to. Objects without one, or of an
// unexpected shape, have none.
func customerOf(object jsontext.Value) string {
	var o struct {
		ID       string         `json:"id"`
		Object   string         `json:"object"`
		Customer jsontext.Value `json:"customer"`
	}
	if len(object) == 0 || json.Unmarshal(object, &o) != nil {
		return ""
	}
	if o.Object == "customer" {
		return o.ID
	}
	var id string
	if o.Customer.Kind() != '"' || json.Unmarshal(o.Customer, &id) != nil {
		return ""
	}
	return id
}

// completed returns what a checkout session sold, or nil when it is not paid yet or is not from
// this package.
func completed(object jsontext.Value) (*billing.CompletedCheckout, error) {
	var s struct {
		ID            string            `json:"id"`
		Mode          string            `json:"mode"`
		PaymentStatus string            `json:"payment_status"`
		Reference     string            `json:"client_reference_id"`
		AmountTotal   int64             `json:"amount_total"`
		Currency      string            `json:"currency"`
		Metadata      map[string]string `json:"metadata"`
	}
	bad := errors.New("stripe: the event has no valid checkout session")
	if len(object) == 0 || json.Unmarshal(object, &s) != nil {
		return nil, bad
	}
	price := s.Metadata[metaPrice]
	if price == "" || s.PaymentStatus != "paid" && s.PaymentStatus != "no_payment_required" {
		return nil, nil
	}
	quantity, err := strconv.Atoi(s.Metadata[metaQuantity])
	if err != nil || s.ID == "" {
		return nil, bad
	}
	return &billing.CompletedCheckout{
		ID: s.ID, Price: price, Subscription: s.Mode == "subscription", Quantity: quantity,
		Reference: s.Reference, Total: s.AmountTotal, Currency: strings.ToUpper(s.Currency),
	}, nil
}
