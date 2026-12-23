package mail

import (
	"context"

	"github.com/go-origo/origo/core"
)

// Queued is a message ready to be sent later, the input of Deliver.
type Queued struct {
	Mailer  string  `json:"mailer,omitzero"`
	Message Message `json:"message"`
}

// Queued builds and validates m as Send does, without sending it, so that a background
// job can. With origo/queue, bind Deliver to a job and dispatch it:
//
//	var Mail = queue.Job[mail.Queued]("mail.send")
//
//	// routes.Register
//	a.Queue("mail.send").Command(mail.Deliver)
//
//	// any command, also inside db.Transaction
//	msg, err := mail.To(user).Queued(ctx, WelcomeMail{User: user})
//	if err != nil {
//		return err
//	}
//	return Mail.Dispatch(ctx, msg)
//
// The queue stores the whole message, attachments included, so what it says, such as a
// password reset link, is in the database until the job is deleted. A job can run twice,
// and so can its email arrive twice.
func (p Pending) Queued(ctx context.Context, m Mailable) (Queued, error) {
	_, _, msg, err := p.build(ctx, m)
	if err != nil {
		return Queued{}, err
	}
	return Queued{Mailer: p.mailer, Message: msg}, nil
}

// Deliver is a command that sends a Queued message.
func Deliver(ctx context.Context, in Queued) (core.NoOutput, core.NoErrors) {
	err := Use(in.Mailer).Send(ctx, in.Message)
	return core.NoOutput{}, err
}
