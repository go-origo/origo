package mail

import (
	"context"
	"log/slog"
)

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
		"from", msg.From.Email,
		"to", to,
		"cc", cc,
		"bcc_count", len(msg.Bcc),
		"subject", msg.Subject,
		"attachments", len(msg.Attachments),
		"tags", msg.Tags,
	)
	return nil
}
