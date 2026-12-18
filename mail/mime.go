package mail

import (
	"bytes"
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
)

// EncodeMIME renders msg as the RFC 5322 MIME message the smtp driver sends,
// for transports that submit raw messages (such as origo/mail/ses): Date is
// the send time of the Send that ctx belongs to (or core.Now), Bcc is left out
// of the headers, and attachments are base64 parts of multipart/mixed. It
// validates msg first, so a message built by hand cannot inject headers.
func EncodeMIME(ctx context.Context, msg Message) ([]byte, error) {
	if err := validateMessage(msg, 0); err != nil {
		return nil, err
	}
	return encodeMIME(msg, sendTime(ctx))
}

func encodeMIME(msg Message, now time.Time) ([]byte, error) {
	var buf bytes.Buffer
	writeHeader := func(k, v string) {
		buf.WriteString(k)
		buf.WriteString(": ")
		buf.WriteString(v)
		buf.WriteString("\r\n")
	}

	writeHeader("Date", now.UTC().Format(time.RFC1123Z))
	writeHeader("Message-ID", messageID(msg.From.Email))
	writeHeader("From", msg.From.String())
	if len(msg.To) > 0 {
		writeHeader("To", formatAddresses(msg.To))
	}
	if len(msg.Cc) > 0 {
		writeHeader("Cc", formatAddresses(msg.Cc))
	}
	// Bcc is intentionally omitted from headers; SMTP receives it via RCPT TO.
	if len(msg.ReplyTo) > 0 {
		writeHeader("Reply-To", formatAddresses(msg.ReplyTo))
	}
	writeHeader("Subject", encodeSubject(msg.Subject))
	for _, k := range slices.Sorted(maps.Keys(msg.Headers)) {
		writeHeader(k, encodeHeaderValue(msg.Headers[k]))
	}
	writeHeader("MIME-Version", "1.0")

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
		ct := att.ContentType
		if ct == "" {
			ct = "application/octet-stream"
		}
		disp := "attachment"
		if att.Inline {
			disp = "inline"
		}
		h := make(textproto.MIMEHeader)
		h.Set("Content-Type", mime.FormatMediaType(ct, map[string]string{"name": att.Filename}))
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

func formatAddresses(addrs []Address) string {
	parts := make([]string, len(addrs))
	for i, a := range addrs {
		parts[i] = a.String()
	}
	return strings.Join(parts, ", ")
}

func encodeSubject(s string) string {
	return encodeHeaderValue(s)
}

func encodeHeaderValue(s string) string {
	for i := range len(s) {
		if s[i] >= 0x80 {
			return mime.QEncoding.Encode("utf-8", s)
		}
	}
	return s
}

func messageID(fromEmail string) string {
	domain := "localhost"
	if _, d, ok := strings.Cut(fromEmail, "@"); ok && d != "" {
		domain = d
	}
	return "<" + rand.Text() + "@" + domain + ">"
}
