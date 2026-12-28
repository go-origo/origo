package mail

import (
	"context"
	"log/slog"
)

// logTransport shows the whole message to the developer, as Laravel does, so that a reset
// link can be opened locally: deploy:check warns about it in production.
type logTransport struct {
	logger *slog.Logger
}

func (t *logTransport) Send(ctx context.Context, msg Message) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	l := t.logger
	if l == nil {
		l = slog.Default()
	}
	to := make([]string, len(msg.To))
	for i, a := range msg.To {
		to[i] = a.Email
	}
	cc := make([]string, len(msg.Cc))
	for i, a := range msg.Cc {
		cc[i] = a.Email
	}
	l.InfoContext(ctx, "mail sent",
		"id", msg.ID,
		"from", msg.From.Email,
		"to", to,
		"cc", cc,
		"bcc_count", len(msg.Bcc),
		"subject", msg.Subject,
		"attachments", len(msg.Attachments),
		"tags", msg.Tags,
		"text", msg.Text,
	)
	if msg.HTML != "" {
		l.DebugContext(ctx, "mail sent html", "id", msg.ID, "html", msg.HTML)
	}
	return nil
}
