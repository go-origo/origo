package mail

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	netmail "net/mail"
	"net/textproto"
	"strings"
	"testing"
	"time"
)

func testMessage() Message {
	return Message{From: NamedAddr("Élodie", "from@example.com"), To: []Address{Addr("to@example.com")}, Cc: []Address{Addr("cc@example.com")}, Bcc: []Address{Addr("hidden@example.com")}, ReplyTo: []Address{Addr("reply@example.com")}, Subject: "Héllo", Text: "plain = café", Headers: map[string]string{"X-Zed": "z", "X-Alpha": "a"}}
}

func TestMIME(t *testing.T) {
	for _, tc := range []struct {
		name, text, html string
		attachments      bool
	}{{"plain", "plain = café", "", false}, {"html", "", "<b>café</b>", false}, {"alternative", "plain = café", "<b>café</b>", false}, {"mixed", "plain = café", "<b>café</b>", true}} {
		t.Run(tc.name, func(t *testing.T) {
			msg := testMessage()
			msg.ID = "order-42"
			msg.Text = tc.text
			msg.HTML = tc.html
			if tc.attachments {
				msg.Attachments = []Attachment{{Filename: "file.bin", Data: []byte{0, 1, 2, 255}}, {Filename: "logo.png", Data: []byte("logo"), Inline: true, ContentID: "logo@origo"}}
			}
			now := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
			raw, err := encodeMIME(msg, now)
			if err != nil {
				t.Fatal(err)
			}
			m, err := netmail.ReadMessage(bytes.NewReader(raw))
			if err != nil {
				t.Fatal(err)
			}
			if m.Header.Get("Bcc") != "" || m.Header.Get("Reply-To") == "" || m.Header.Get("Date") != now.Format(time.RFC1123Z) {
				t.Fatalf("headers: %v", m.Header)
			}
			if got := m.Header.Get("Message-ID"); got != "<order-42@example.com>" {
				t.Fatalf("Message-ID = %q", got)
			}
			if bytes.Index(raw, []byte("X-Alpha:")) > bytes.Index(raw, []byte("X-Zed:")) {
				t.Fatal("headers not sorted")
			}
			subject, err := new(mime.WordDecoder).DecodeHeader(m.Header.Get("Subject"))
			if err != nil || subject != msg.Subject {
				t.Fatalf("subject %q: %v", subject, err)
			}
			from, err := netmail.ParseAddress(m.Header.Get("From"))
			if err != nil || from.Name != msg.From.Name {
				t.Fatalf("from %v: %v", from, err)
			}
			checkBody := func(ct string, r io.Reader) {
				typ, params, e := mime.ParseMediaType(ct)
				if e != nil {
					t.Fatal(e)
				}
				if typ == "multipart/alternative" {
					mr := multipart.NewReader(r, params["boundary"])
					for _, want := range []string{tc.text, tc.html} {
						p, e := mr.NextRawPart()
						if e != nil {
							t.Fatal(e)
						}
						b, e := io.ReadAll(quotedprintable.NewReader(p))
						if e != nil || string(b) != want {
							t.Fatalf("body %q %v", b, e)
						}
					}
					return
				}
				b, e := io.ReadAll(quotedprintable.NewReader(r))
				want := tc.text
				if typ == "text/html" {
					want = tc.html
				}
				if e != nil || string(b) != want {
					t.Fatalf("body %q %v", b, e)
				}
			}
			if !tc.attachments {
				checkBody(m.Header.Get("Content-Type"), m.Body)
				return
			}
			_, params, err := mime.ParseMediaType(m.Header.Get("Content-Type"))
			if err != nil {
				t.Fatal(err)
			}
			mr := multipart.NewReader(m.Body, params["boundary"])
			p, err := mr.NextRawPart()
			if err != nil {
				t.Fatal(err)
			}
			checkBody(p.Header.Get("Content-Type"), p)
			for _, a := range msg.Attachments {
				p, err = mr.NextRawPart()
				if err != nil {
					t.Fatal(err)
				}
				b, e := io.ReadAll(base64.NewDecoder(base64.StdEncoding, p))
				if e != nil || !bytes.Equal(b, a.Data) {
					t.Fatalf("attachment %x %v", b, e)
				}
				disposition, _, e := mime.ParseMediaType(p.Header.Get("Content-Disposition"))
				want := "attachment"
				if a.Inline {
					want = "inline"
				}
				if e != nil || disposition != want {
					t.Fatalf("disposition %q %v", disposition, e)
				}
				if a.Inline && p.Header.Get("Content-Id") != "<logo@origo>" {
					t.Fatal(p.Header)
				}
			}
		})
	}
}

func FuzzValidateAndEncode(f *testing.F) {
	f.Add("hello", "from@example.com", "to@example.com", "X-Test", "value", "file.txt")
	f.Add("x\r\nBcc: evil", "a@b", "c@d", "X-A", "x", "x")
	f.Fuzz(func(t *testing.T, subject, from, to, key, value, filename string) {
		msg := Message{From: Addr(from), To: []Address{Addr(to)}, Subject: subject, Text: "body", Headers: map[string]string{key: value}, Attachments: []Attachment{{Filename: filename, Data: []byte("x")}}}
		if validateMessage(msg, 0) != nil {
			return
		}
		raw, err := encodeMIME(msg, time.Unix(0, 0))
		if err != nil {
			// Only an address or header name too long to fold is refused.
			if errors.Is(err, ErrDelivery) && (len(from) > 900 || len(to) > 900 || len(key) > 900) {
				return
			}
			t.Fatal(err)
		}
		if l := longestLine(raw); l > maxLine {
			t.Fatalf("line of %d bytes", l)
		}
		m, err := netmail.ReadMessage(bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		if m.Header.Get("Bcc") != "" || len(m.Header) != 8 || len(m.Header[textproto.CanonicalMIMEHeaderKey(key)]) != 1 || strings.Contains(m.Header.Get(key), "\n") {
			t.Fatalf("unexpected headers: %v", m.Header)
		}
	})
}

func longestLine(raw []byte) int {
	longest := 0
	for line := range bytes.SplitSeq(raw, []byte("\r\n")) {
		longest = max(longest, len(line))
	}
	return longest
}

func TestMIMEFoldsHeaders(t *testing.T) {
	msg := testMessage()
	msg.To = nil
	for i := range 50 {
		msg.To = append(msg.To, NamedAddr(fmt.Sprintf("Customer %d", i), fmt.Sprintf("customer%02d@example.com", i)))
	}
	msg.Cc = []Address{NamedAddr(strings.TrimSpace(strings.Repeat("Клиент ", 40)), "cc@example.com"), NamedAddr(strings.Repeat("n", 1200), "long@example.com")}
	msg.Subject = strings.Repeat("Привет", 50)
	msg.Headers = map[string]string{"X-Long": strings.Repeat("v", 1200), "X-Words": strings.Repeat("word ", 300)}
	raw, err := encodeMIME(msg, time.Unix(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	if l := longestLine(raw); l > foldWidth {
		t.Fatalf("longest line is %d bytes:\n%s", l, raw)
	}
	m, err := netmail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	dec := new(mime.WordDecoder)
	for k, want := range map[string]string{"Subject": msg.Subject, "X-Long": msg.Headers["X-Long"], "X-Words": strings.TrimSpace(msg.Headers["X-Words"])} {
		if got, err := dec.DecodeHeader(m.Header.Get(k)); err != nil || got != want {
			t.Errorf("%s = %q, %v", k, got, err)
		}
	}
	for k, want := range map[string][]Address{"To": msg.To, "Cc": msg.Cc} {
		got, err := m.Header.AddressList(k)
		if err != nil || len(got) != len(want) {
			t.Fatalf("%s: %v %v", k, got, err)
		}
		for i, a := range got {
			if a.Address != want[i].Email || a.Name != want[i].Name {
				t.Errorf("%s[%d] = %q <%s>", k, i, a.Name, a.Address)
			}
		}
	}

	msg.Cc = []Address{Addr(strings.Repeat("x", 1000) + "@example.com")}
	if _, err := encodeMIME(msg, time.Unix(0, 0)); !errors.Is(err, ErrDelivery) {
		t.Fatalf("unfoldable address: %v", err)
	}
}

// An attachment type with a parameter.
func TestAttachmentContentType(t *testing.T) {
	for _, ct := range []string{"text/csv", "text/csv; charset=utf-8", ""} {
		t.Run(ct, func(t *testing.T) {
			raw, err := EncodeMIME(t.Context(), Message{
				From: Addr("a@example.com"), To: []Address{Addr("b@example.com")}, Subject: "s", Text: "t",
				Attachments: []Attachment{AttachBytes("r.csv", ct, []byte("a,b"))},
			})
			if err != nil {
				t.Fatal(err)
			}
			want := "Content-Type: " + ct + "; name=r.csv\r\n"
			if ct == "" {
				want = "Content-Type: application/octet-stream; name=r.csv\r\n"
			}
			if !strings.Contains(string(raw), want) {
				t.Errorf("no %q in:\n%s", want, raw)
			}
		})
	}
}
