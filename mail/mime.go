package mail

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"maps"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/textproto"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// EncodeMIME renders msg as the RFC 5322 MIME message the smtp driver sends,
// for transports that submit raw messages (such as origo/mail/ses): Date is
// the send time of the Send that ctx belongs to (or core.Now), Bcc is left out
// of the headers, and attachments are base64 parts of multipart/mixed. Header
// lines are folded to 78 bytes where they have spaces, and never exceed 998
// (RFC 5322 2.1.1): a word too long to fold becomes RFC 2047 encoded-words,
// and an address that long fails with ErrDelivery. It validates msg first, so
// a message built by hand cannot inject headers.
func EncodeMIME(ctx context.Context, msg Message) ([]byte, error) {
	if err := validateMessage(msg, 0); err != nil {
		return nil, err
	}
	return encodeMIME(msg, sendTime(ctx))
}

func encodeMIME(msg Message, now time.Time) ([]byte, error) {
	var buf bytes.Buffer
	tooLong := false
	writeHeader := func(k, v string) {
		if !writeFolded(&buf, k, v) {
			tooLong = true
		}
	}

	writeHeader("Date", now.UTC().Format(time.RFC1123Z))
	writeHeader("Message-ID", messageID(msg))
	writeHeader("From", formatAddress("From", msg.From))
	if len(msg.To) > 0 {
		writeHeader("To", formatAddresses("To", msg.To))
	}
	if len(msg.Cc) > 0 {
		writeHeader("Cc", formatAddresses("Cc", msg.Cc))
	}
	// Bcc is intentionally omitted from headers; SMTP receives it via RCPT TO.
	if len(msg.ReplyTo) > 0 {
		writeHeader("Reply-To", formatAddresses("Reply-To", msg.ReplyTo))
	}
	writeHeader("Subject", encodeHeaderValue("Subject", msg.Subject))
	for _, k := range slices.Sorted(maps.Keys(msg.Headers)) {
		writeHeader(k, encodeHeaderValue(k, msg.Headers[k]))
	}
	writeHeader("MIME-Version", "1.0")
	if tooLong {
		// SMTP servers and SES refuse lines over 998 bytes (RFC 5322 2.1.1);
		// only an address or header name that long gets here.
		return nil, fail(ErrDelivery, "", "encode", "a header line exceeds 998 bytes", nil)
	}

	if len(msg.Attachments) == 0 {
		if err := writeBodyPart(&buf, msg.Text, msg.HTML); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	}

	mixed := multipart.NewWriter(&buf)
	writeHeader("Content-Type", fmt.Sprintf(`multipart/mixed; boundary=%q`, mixed.Boundary()))
	buf.WriteString("\r\n")

	var bodyBuf bytes.Buffer
	if err := writeBodyPart(&bodyBuf, msg.Text, msg.HTML); err != nil {
		return nil, err
	}
	rawHeaders, rawBody, ok := bytes.Cut(bodyBuf.Bytes(), []byte("\r\n\r\n"))
	if !ok {
		return nil, fail(ErrDelivery, "", "encode", "malformed MIME body part", nil)
	}
	partHeader := parsePartHeaders(rawHeaders)
	pw, err := mixed.CreatePart(partHeader)
	if err != nil {
		return nil, err
	}
	if _, err := pw.Write(rawBody); err != nil {
		return nil, err
	}

	for _, att := range msg.Attachments {
		// FormatMediaType returns "" for a type that carries parameters.
		ct, params, err := mime.ParseMediaType(att.ContentType)
		if err != nil {
			ct, params = "application/octet-stream", map[string]string{}
		}
		params["name"] = att.Filename
		disp := "attachment"
		if att.Inline {
			disp = "inline"
		}
		h := make(textproto.MIMEHeader)
		h.Set("Content-Type", mime.FormatMediaType(ct, params))
		h.Set("Content-Transfer-Encoding", "base64")
		h.Set("Content-Disposition", mime.FormatMediaType(disp, map[string]string{"filename": att.Filename}))
		if att.ContentID != "" {
			cid := strings.Trim(att.ContentID, "<>")
			h.Set("Content-ID", "<"+cid+">")
		}
		aw, err := mixed.CreatePart(h)
		if err != nil {
			return nil, err
		}
		if err := writeBase64Wrapped(aw, att.Data); err != nil {
			return nil, err
		}
	}
	if err := mixed.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writeBodyPart(buf *bytes.Buffer, text, html string) error {
	switch {
	case text != "" && html != "":
		alt := multipart.NewWriter(buf)
		fmt.Fprintf(buf, "Content-Type: multipart/alternative; boundary=%q\r\n\r\n", alt.Boundary())
		if err := writeQPPart(alt, "text/plain; charset=utf-8", text); err != nil {
			return err
		}
		if err := writeQPPart(alt, "text/html; charset=utf-8", html); err != nil {
			return err
		}
		return alt.Close()
	case html != "":
		buf.WriteString("Content-Type: text/html; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n")
		return writeQP(buf, html)
	default:
		buf.WriteString("Content-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n")
		return writeQP(buf, text)
	}
}

func writeQPPart(w *multipart.Writer, contentType, body string) error {
	h := make(textproto.MIMEHeader)
	h.Set("Content-Type", contentType)
	h.Set("Content-Transfer-Encoding", "quoted-printable")
	pw, err := w.CreatePart(h)
	if err != nil {
		return err
	}
	return writeQP(pw, body)
}

func writeQP(w interface{ Write([]byte) (int, error) }, body string) error {
	qp := quotedprintable.NewWriter(w)
	if _, err := qp.Write([]byte(body)); err != nil {
		return err
	}
	return qp.Close()
}

func writeBase64Wrapped(w interface{ Write([]byte) (int, error) }, data []byte) error {
	encoded := base64.StdEncoding.EncodeToString(data)
	const lineLen = 76
	for encoded != "" {
		n := min(lineLen, len(encoded))
		if _, err := w.Write([]byte(encoded[:n] + "\r\n")); err != nil {
			return err
		}
		encoded = encoded[n:]
	}
	return nil
}

func parsePartHeaders(raw []byte) textproto.MIMEHeader {
	h := make(textproto.MIMEHeader)
	for line := range strings.SplitSeq(string(raw), "\r\n") {
		if k, v, ok := strings.Cut(line, ":"); ok {
			h.Add(strings.TrimSpace(k), strings.TrimSpace(v))
		}
	}
	return h
}

// Header lines are folded at spaces to at most foldWidth bytes where the
// words allow it (RFC 5322 2.2.3); no line may exceed maxLine bytes.
const (
	foldWidth = 78
	maxLine   = 998
)

// writeFolded writes "k: v" folded before spaces of v, so unfolding restores
// it exactly. It reports false when a word leaves a line over maxLine bytes.
func writeFolded(buf *bytes.Buffer, k, v string) bool {
	buf.WriteString(k)
	buf.WriteByte(':')
	n, ok := len(k)+1, true
	// The first line has text (the name); a continuation line must get a word
	// before it may fold again, so no line is only whitespace.
	hasText := true
	for w := range strings.SplitSeq(v, " ") {
		if w != "" && hasText && n+1+len(w) > foldWidth {
			buf.WriteString("\r\n")
			ok = ok && n <= maxLine
			n, hasText = 0, false
		}
		buf.WriteByte(' ')
		buf.WriteString(w)
		n += 1 + len(w)
		hasText = hasText || w != ""
	}
	buf.WriteString("\r\n")
	return ok && n <= maxLine
}

// longestWord returns the length of the longest space-separated word of s.
func longestWord(s string) int {
	longest := 0
	for w := range strings.SplitSeq(s, " ") {
		longest = max(longest, len(w))
	}
	return longest
}

// fits reports whether every word of v fits on a folded line of header k.
func fits(k, v string) bool {
	return len(k)+2+longestWord(v) <= maxLine
}

func formatAddress(k string, a Address) string {
	s := a.String()
	if fits(k, s) || a.Name == "" {
		return s
	}
	// A display name with a word too long to fold becomes encoded-words.
	return encodeWords(a.Name) + " <" + a.Email + ">"
}

func formatAddresses(k string, addrs []Address) string {
	parts := make([]string, len(addrs))
	for i, a := range addrs {
		parts[i] = formatAddress(k, a)
	}
	return strings.Join(parts, ", ")
}

func encodeHeaderValue(k, s string) string {
	for i := range len(s) {
		if s[i] >= 0x80 {
			return mime.QEncoding.Encode("utf-8", s)
		}
	}
	if !fits(k, s) {
		return encodeWords(s)
	}
	return s
}

// encodeWords B-encodes s as space-separated RFC 2047 encoded-words of at
// most 75 bytes, split on rune boundaries, whatever s contains: unlike
// mime.WordEncoder, it also encodes plain ASCII, so a long word can fold.
func encodeWords(s string) string {
	const maxChunk = 45 // 60 base64 bytes plus 12 for "=?utf-8?b?" and "?="
	var b strings.Builder
	for s != "" {
		n := 0
		for n < len(s) {
			_, size := utf8.DecodeRuneInString(s[n:])
			if n > 0 && n+size > maxChunk {
				break
			}
			n += size
		}
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString("=?utf-8?b?")
		b.WriteString(base64.StdEncoding.EncodeToString([]byte(s[:n])))
		b.WriteString("?=")
		s = s[n:]
	}
	return b.String()
}

func messageID(msg Message) string {
	domain := "localhost"
	if _, d, ok := strings.Cut(msg.From.Email, "@"); ok && d != "" {
		domain = d
	}
	return "<" + cmp.Or(msg.ID, rand.Text()) + "@" + domain + ">"
}
