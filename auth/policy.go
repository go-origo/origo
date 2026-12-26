package auth

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/internal/channel"
)

// Ability decides whether a user may do something. It returns nil to allow it, what
// Allow or Deny return to refuse, or any other error, such as the database's, which
// fails the call. Guests are refused without calling it. Write a policy as a function
// that takes the records the decision is about:
//
//	func UpdatePost(post *models.Post) auth.Ability[models.User] {
//		return func(_ context.Context, user *models.User) error {
//			return auth.Allow(user.ID == post.UserID)
//		}
//	}
type Ability[U any] func(ctx context.Context, user *U) error

// GuestAbility is an Ability that also runs for guests, with a nil user.
type GuestAbility[U any] func(ctx context.Context, user *U) error

// Denial is the refusal of an Ability. A command returns it without declaring it, as it
// does a validation error. Every channel shows its message, with the category of its
// status.
type Denial struct {
	// Status is the HTTP status of the response, 400 to 599. Any other fails the call as
	// an internal error.
	Status int
	// Message is shown to the client: the standard text of Status when empty.
	Message string
}

// Error returns the message.
func (d *Denial) Error() string { return cmp.Or(d.Message, d.name()) }

// name is the standard text of Status. A status without one, such as 419, is a plain
// "Forbidden".
func (d *Denial) name() string {
	return cmp.Or(http.StatusText(d.Status), http.StatusText(http.StatusForbidden))
}

// Unwrap returns the public error of origo that the channels show.
func (d *Denial) Unwrap() error {
	if d.Status < 400 || d.Status > 599 {
		return nil
	}
	category := core.CategoryForbidden
	switch d.Status {
	case http.StatusUnauthorized:
		category = core.CategoryUnauthenticated
	case http.StatusNotFound, http.StatusGone:
		category = core.CategoryNotFound
	case http.StatusConflict:
		category = core.CategoryConflict
	case http.StatusTooManyRequests:
		category = core.CategoryLimited
	}
	code := strings.NewReplacer(" ", "_", "-", "_", "'", "").Replace(strings.ToLower(d.name()))
	e := core.ChannelError(channel.Key{}, category, code, d.Error())
	e.Tag = reflect.StructTag(fmt.Sprintf(`http:"status=%d"`, d.Status))
	return e
}

// Allow returns nil when allowed is true, and otherwise a 403 Denial: "This action is
// unauthorized."
func Allow(allowed bool) error {
	if allowed {
		return nil
	}
	return Deny("This action is unauthorized.")
}

// Deny returns a 403 Denial that tells the client why.
func Deny(message string) error { return &Denial{Status: http.StatusForbidden, Message: message} }

// DenyAsNotFound returns a 404 Denial, to hide that the record exists. Return it for a
// record that is missing too, so that the two answers are the same.
func DenyAsNotFound() error { return DenyWithStatus(http.StatusNotFound) }

// DenyWithStatus returns a Denial with an HTTP status and its standard text.
func DenyWithStatus(status int) error { return &Denial{Status: status} }

// Can reports whether the logged-in user passes ability. Its error is one that is not a
// Denial, such as the database's. It panics where User does.
func Can[U Authenticatable, A ~func(ctx context.Context, user *U) error](ctx context.Context, ability A) (bool, error) {
	return allowed(Authorize[U](ctx, ability))
}

// Authorize returns nil when the logged-in user passes ability, and otherwise the
// Denial or the error of ability. It panics where User does.
func Authorize[U Authenticatable, A ~func(ctx context.Context, user *U) error](ctx context.Context, ability A) error {
	return AuthorizeFor(ctx, User[U](ctx), ability)
}

// Allows is Can for a user you pass, or any other subject such as a team. A nil user is
// a guest.
func Allows[U any, A ~func(ctx context.Context, user *U) error](ctx context.Context, user *U, ability A) (bool, error) {
	return allowed(AuthorizeFor(ctx, user, ability))
}

// AuthorizeFor is Authorize for a user you pass, or any other subject such as a team. A
// nil user is a guest.
func AuthorizeFor[U any, A ~func(ctx context.Context, user *U) error](ctx context.Context, user *U, ability A) error {
	if _, guests := any(ability).(GuestAbility[U]); user == nil && !guests {
		return Allow(false)
	}
	return ability(ctx, user)
}

func allowed(err error) (bool, error) {
	if _, denied := errors.AsType[*Denial](err); denied {
		return false, nil
	}
	return err == nil, err
}
