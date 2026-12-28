package sms

import (
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Message is one validated text message, ready for a Transport.
type Message struct {
	// ID is a UUIDv7 that a queued message keeps when it is tried again: Telnyx gets it
	// as the Idempotency-Key.
	ID string `json:"id"`
	// From is a number, a short code or an alphanumeric sender ID. It is empty when none
	// is configured, for a provider that picks one itself.
	From string `json:"from,omitzero"`
	// To is a phone number in E.164 form, such as +15555550123.
	To string `json:"to"`
	// Text is what the message says. A provider splits a long one, and charges for each
	// part: 160 characters, or 70 with an emoji or another one outside the GSM alphabet.
	Text string `json:"text"`
}

// Normalize returns phone in E.164 form, a "+" and 7 to 15 digits that start with the
// country code. It removes spaces, hyphens, dots and parentheses, and takes a leading 00
// for the "+":
//
//	sms.Normalize("+1 (555) 555-0123") // +15555550123
//	sms.Normalize("0039 02 5550 0100") // +390255500100
//
// Any other number fails with ErrInvalidNumber, also a national one such as 555-0123:
// the same digits are a number in many countries, so Normalize does not guess. Nor does it
// for +44 (0)20 7946 0018, whose (0) is dialed only inside the country: most countries drop
// that zero, Italy keeps it. Store what Normalize returns when users enter their number.
func Normalize(phone string) (string, error) {
	digits := strings.Map(func(r rune) rune {
		if strings.ContainsRune(" -.", r) {
			return -1
		}
		return r
	}, phone)
	if strings.Contains(digits, "(0)") {
		return "", &Error{Kind: ErrInvalidNumber, Detail: "the phone number has a (0), which is dialed only inside its country: write it as it is dialed from abroad"}
	}
	digits = strings.NewReplacer("(", "", ")", "").Replace(digits)
	digits, ok := strings.CutPrefix(digits, "+")
	if !ok {
		digits, ok = strings.CutPrefix(digits, "00")
	}
	if !ok || len(digits) < 7 || len(digits) > 15 || digits[0] == '0' || strings.Trim(digits, "0123456789") != "" {
		return "", &Error{Kind: ErrInvalidNumber, Detail: "the phone number is not in E.164 form, with its country code"}
	}
	return "+" + digits, nil
}

// maxShortCode is the length of the longest short codes, those of 8 digits.
const maxShortCode = 8

// normalizeFrom returns a sender in the form providers take: a number in E.164 form, and a
// short code or an alphanumeric sender ID as it is.
func normalizeFrom(from string) (string, error) {
	digits := 0
	for _, r := range from {
		if r >= '0' && r <= '9' {
			digits++
		}
	}
	number := digits > maxShortCode && !strings.ContainsFunc(from, unicode.IsLetter)
	if number || strings.HasPrefix(from, "+") {
		number, err := Normalize(from)
		if err != nil {
			return "", errors.New("must be a number with its country code, a short code or a sender ID")
		}
		return number, nil
	}
	if !utf8.ValidString(from) || strings.ContainsFunc(from, unicode.IsControl) {
		return "", errors.New("contains control characters")
	}
	return from, nil
}

func checkText(text string) error {
	if strings.TrimSpace(text) == "" {
		return &Error{Kind: ErrInvalidMessage, Detail: "the message has no text"}
	}
	if !utf8.ValidString(text) {
		return &Error{Kind: ErrInvalidMessage, Detail: "the text is not valid UTF-8"}
	}
	return nil
}
