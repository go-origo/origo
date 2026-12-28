package sms

import (
	"cmp"
	"context"
	"log/slog"
	"strings"
)

type logTransport struct{ logger *slog.Logger }

func (t logTransport) Send(ctx context.Context, msg Message) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	l := cmp.Or(t.logger, slog.Default())
	l.InfoContext(ctx, "sms logged", "id", msg.ID, "from", mask(msg.From), "to", mask(msg.To))
	l.DebugContext(ctx, "sms logged text", "id", msg.ID, "text", msg.Text)
	return nil
}

// mask hides all but the last four digits of a number, and leaves a short code or a sender
// ID as it is.
func mask(phone string) string {
	if !strings.HasPrefix(phone, "+") || len(phone) < 5 {
		return phone
	}
	return "+" + strings.Repeat("*", len(phone)-5) + phone[len(phone)-4:]
}
