package sms_test

import (
	"errors"
	"regexp"
	"testing"

	"github.com/go-origo/origo/sms"
)

func TestNormalize(t *testing.T) {
	for phone, want := range map[string]string{
		"+15555550123":         "+15555550123",
		"+1 (555) 555-0123":    "+15555550123",
		" +44 20.7946.0958 ":   "+442079460958",
		"0039 02 5550 0100":    "+390255500100",
		"(00)15555550123":      "+15555550123",
		"+39 (02) 5550 0100":   "+390255500100",
		"+6834002":             "+6834002",
		"+123456789012345":     "+123456789012345",
		"":                     "",
		"+":                    "",
		"00":                   "",
		"555-0123":             "",
		"+44 (0)20 7946 0018":  "",
		"+49 (0) 30 901820":    "",
		"0044 ( 0 )2079460018": "",
		"15555550123":          "",
		"+0155555501":          "",
		"000155555501":         "",
		"++15555550123":        "",
		"00+15555550123":       "",
		"+123456":              "",
		"+1234567890123456":    "",
		"+1555555012x":         "",
		"+1555\n5550123":       "",
		"+١٥٥٥٥٥٥٠١٢٣":         "",
	} {
		got, err := sms.Normalize(phone)
		if got != want || (err != nil) != (want == "") || err != nil && !errors.Is(err, sms.ErrInvalidNumber) {
			t.Errorf("Normalize(%q) = %q, %v, want %q", phone, got, err, want)
		}
	}
}

func FuzzNormalize(f *testing.F) {
	for _, phone := range []string{"+1 (555) 555-0123", "0039 02 5550 0100", "+44 (0)20 7946 0018", "555-0123", "", "+\xff"} {
		f.Add(phone)
	}
	e164 := regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)
	f.Fuzz(func(t *testing.T, phone string) {
		got, err := sms.Normalize(phone)
		if err != nil {
			if got != "" {
				t.Errorf("Normalize(%q) = %q with an error", phone, got)
			}
			return
		}
		if !e164.MatchString(got) {
			t.Errorf("Normalize(%q) = %q, not E.164", phone, got)
		}
		if again, err := sms.Normalize(got); err != nil || again != got {
			t.Errorf("Normalize(%q) = %q, %v", got, again, err)
		}
	})
}
