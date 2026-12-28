package mail

import (
	"context"
	"fmt"
	"io/fs"
	"maps"
	"mime"
	netmail "net/mail"
	"path"
	"slices"
	"strings"
)

// Address is an email address with an optional display name.
type Address struct {
	Name  string `json:"name,omitzero"`
	Email string `json:"email"`
}

// Addr returns an Address with no display name.
func Addr(email string) Address { return Address{Email: email} }

// NamedAddr returns an Address with a display name and email.
func NamedAddr(name, email string) Address { return Address{Name: name, Email: email} }

// MailAddress implements Addresser.
func (a Address) MailAddress() Address { return a }

// String formats a as an RFC 5322 mailbox.
func (a Address) String() string {
	return (&netmail.Address{Name: a.Name, Address: a.Email}).String()
}

// Addresser is implemented by types that can be passed directly to To, Cc, and
// Bcc, such as Address or a domain User struct.
type Addresser interface {
	MailAddress() Address
}

// Attachment is a file attached to a Message.
type Attachment struct {
	Filename    string `json:"filename"`
	ContentType string `json:"content_type,omitzero"`
	Data        []byte `json:"data"`
	Inline      bool   `json:"inline,omitzero"`
	ContentID   string `json:"content_id,omitzero"`
}

// AttachBytes returns an Attachment from raw bytes.
func AttachBytes(filename, contentType string, data []byte) Attachment {
	return Attachment{
		Filename:    filename,
		ContentType: contentType,
		Data:        slices.Clone(data),
	}
}

// AttachFS reads path from fsys and returns it as an Attachment. If filename is
// empty, the base name of path is used.
func AttachFS(fsys fs.FS, filePath, filename, contentType string) (Attachment, error) {
	if fsys == nil {
		return Attachment{}, fail(ErrInvalidMessage, "", "attach", "attachment filesystem is nil", nil)
	}
	data, err := fs.ReadFile(fsys, filePath)
	if err != nil {
		return Attachment{}, fail(ErrInvalidMessage, "", "attach", "read attachment", err)
	}
	if filename == "" {
		filename = path.Base(filePath)
	}
	return Attachment{
		Filename:    filename,
		ContentType: contentType,
		Data:        data,
	}, nil
}

// Message is one email ready to send. Message implements Mailable so callers
// can pass it directly to Send or Pending.Send.
type Message struct {
	// ID identifies the email across its delivery attempts: origo/mail/resend sends it
	// as the Idempotency-Key, and it is the left part of the Message-ID header. Empty
	// is a new UUIDv7 for each Send or Queue, which a queued message keeps when it is
	// tried again. Set it to make a retry of your own safe: at most 256 visible ASCII
	// characters, without <, > and @.
	ID      string    `json:"id,omitzero"`
	From    Address   `json:"from"`
	To      []Address `json:"to,omitzero"`
	Cc      []Address `json:"cc,omitzero"`
	Bcc     []Address `json:"bcc,omitzero"`
	ReplyTo []Address `json:"reply_to,omitzero"`
	Subject string    `json:"subject,omitzero"`
	// View is the HTML body as a template of Config.Templates: its path without the
	// extension, such as "order-shipped" for order-shipped.html. The text body is
	// generated from the same view, unless TextView or Text sets another. Sending and
	// queuing replace View, Data and TextView with the bodies they render.
	View string `json:"-"`
	// Data is what View and TextView display.
	Data any `json:"-"`
	// TextView is the text body as a .txt template of Config.Templates.
	TextView string `json:"-"`
	// Text is the text body, instead of one from TextView or generated from the HTML.
	Text string `json:"text,omitzero"`
	// HTML is an HTML body for a message without a View.
	HTML        string            `json:"html,omitzero"`
	Headers     map[string]string `json:"headers,omitzero"`
	Attachments []Attachment      `json:"attachments,omitzero"`
	Tags        []string          `json:"tags,omitzero"`
	Metadata    map[string]string `json:"metadata,omitzero"`
}

// Build implements Mailable.
func (m Message) Build(context.Context) (Message, error) { return m, nil }

// HasTo reports whether email is in To (case-insensitive).
func (m Message) HasTo(email string) bool { return hasAddr(m.To, email) }

// HasCc reports whether email is in Cc (case-insensitive).
func (m Message) HasCc(email string) bool { return hasAddr(m.Cc, email) }

// HasBcc reports whether email is in Bcc (case-insensitive).
func (m Message) HasBcc(email string) bool { return hasAddr(m.Bcc, email) }

// Recipients returns all envelope recipients (To, Cc, and Bcc) in order.
func (m Message) Recipients() []Address {
	out := make([]Address, 0, len(m.To)+len(m.Cc)+len(m.Bcc))
	out = append(out, m.To...)
	out = append(out, m.Cc...)
	out = append(out, m.Bcc...)
	return out
}

func (m Message) clone() Message {
	m.To = slices.Clone(m.To)
	m.Cc = slices.Clone(m.Cc)
	m.Bcc = slices.Clone(m.Bcc)
	m.ReplyTo = slices.Clone(m.ReplyTo)
	m.Headers = maps.Clone(m.Headers)
	m.Tags = slices.Clone(m.Tags)
	m.Metadata = maps.Clone(m.Metadata)
	if len(m.Attachments) > 0 {
		atts := make([]Attachment, len(m.Attachments))
		for i, a := range m.Attachments {
			a.Data = slices.Clone(a.Data)
			atts[i] = a
		}
		m.Attachments = atts
	}
	return m
}

// Mailable builds a Message from typed domain data.
type Mailable interface {
	Build(ctx context.Context) (Message, error)
}

func hasAddr(list []Address, email string) bool {
	for _, a := range list {
		if strings.EqualFold(a.Email, email) {
			return true
		}
	}
	return false
}

// reservedHeaders cannot be overridden through Message.Headers so callers
// cannot spoof envelope or MIME structure headers.
var reservedHeaders = map[string]struct{}{
	"from":                      {},
	"to":                        {},
	"cc":                        {},
	"bcc":                       {},
	"reply-to":                  {},
	"subject":                   {},
	"date":                      {},
	"message-id":                {},
	"mime-version":              {},
	"content-type":              {},
	"content-transfer-encoding": {},
	"content-disposition":       {},
}

func hasUnsafeHeaderChars(s string) bool {
	return strings.ContainsAny(s, "\r\n\x00")
}

func validHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for i := range len(name) {
		c := name[i]
		isLetter := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
		isDigit := c >= '0' && c <= '9'
		if !isLetter && !isDigit && c != '-' {
			return false
		}
	}
	return true
}

func validateAddress(a Address) error {
	if hasUnsafeHeaderChars(a.Name) || hasUnsafeHeaderChars(a.Email) {
		return fmt.Errorf("address contains control characters")
	}
	if a.Email == "" {
		return fmt.Errorf("email address is empty")
	}
	parsed, err := netmail.ParseAddress(a.Email)
	if err != nil || parsed.Address != a.Email || parsed.Name != "" {
		return fmt.Errorf("invalid email address")
	}
	if !strings.Contains(a.Email, "@") {
		return fmt.Errorf("invalid email address")
	}
	return nil
}

func validID(id string) bool {
	return len(id) <= 256 && !strings.ContainsFunc(id, func(r rune) bool {
		return r <= ' ' || r > '~' || strings.ContainsRune("<>@", r)
	})
}

func validateMessage(msg Message, maxAttachmentBytes int64) error {
	if !validID(msg.ID) {
		return fail(ErrInvalidMessage, "", "validate", "ID must be at most 256 visible ASCII characters without <, > and @", nil)
	}
	if msg.From.Email == "" {
		return fail(ErrMissingFrom, "", "validate", "From address is required", nil)
	}
	if err := validateAddress(msg.From); err != nil {
		return fail(ErrInvalidMessage, "", "validate", "From "+err.Error(), nil)
	}
	if len(msg.To) == 0 && len(msg.Cc) == 0 && len(msg.Bcc) == 0 {
		return fail(ErrNoRecipients, "", "validate", "at least one recipient is required", nil)
	}
	for _, list := range []struct {
		field string
		addrs []Address
	}{
		{"To", msg.To},
		{"Cc", msg.Cc},
		{"Bcc", msg.Bcc},
		{"ReplyTo", msg.ReplyTo},
	} {
		for _, a := range list.addrs {
			if err := validateAddress(a); err != nil {
				return fail(ErrInvalidMessage, "", "validate", list.field+" "+err.Error(), nil)
			}
		}
	}
	if hasUnsafeHeaderChars(msg.Subject) {
		return fail(ErrInvalidMessage, "", "validate", "Subject contains control characters", nil)
	}
	if msg.Text == "" && msg.HTML == "" {
		return fail(ErrInvalidMessage, "", "validate", "message must have a View, Text or HTML body", nil)
	}
	for k, v := range msg.Headers {
		if !validHeaderName(k) {
			return fail(ErrInvalidMessage, "", "validate", "invalid header name", nil)
		}
		if _, reserved := reservedHeaders[strings.ToLower(k)]; reserved {
			return fail(ErrInvalidMessage, "", "validate", fmt.Sprintf("header %q is managed by mail", k), nil)
		}
		if hasUnsafeHeaderChars(v) {
			return fail(ErrInvalidMessage, "", "validate", fmt.Sprintf("header %q contains control characters", k), nil)
		}
	}
	var totalBytes int64
	for _, a := range msg.Attachments {
		if a.Filename == "" || hasUnsafeHeaderChars(a.Filename) || strings.ContainsAny(a.Filename, `/\`) || a.Filename == "." || a.Filename == ".." {
			return fail(ErrInvalidMessage, "", "validate", "invalid attachment filename", nil)
		}
		if hasUnsafeHeaderChars(a.ContentType) || hasUnsafeHeaderChars(a.ContentID) {
			return fail(ErrInvalidMessage, "", "validate", "attachment metadata contains control characters", nil)
		}
		if a.ContentType != "" {
			if _, _, err := mime.ParseMediaType(a.ContentType); err != nil {
				return fail(ErrInvalidMessage, "", "validate", "invalid attachment ContentType", err)
			}
		}
		totalBytes += int64(len(a.Data))
		if maxAttachmentBytes > 0 && totalBytes > maxAttachmentBytes {
			return fail(ErrAttachmentTooLarge, "", "validate", fmt.Sprintf("attachments exceed %d bytes", maxAttachmentBytes), nil)
		}
	}
	return nil
}
