// Package account holds the commands of accounts and logins.
package account

import (
	"context"

	"github.com/go-origo/origo/auth"
	"github.com/go-origo/origo/auth/passkeys"
	"github.com/go-origo/origo/core"

	"github.com/go-origo/origo/auth/passkeys/internal/passkeyse2e/models"
)

// PasskeyLoginOptions starts a login.
func PasskeyLoginOptions(ctx context.Context, _ core.NoInput) (passkeys.Options, core.NoErrors) {
	options, err := passkeys.LoginOptions(ctx)
	return options, err
}

// PasskeyLoginInput is the input of PasskeyLogin.
type PasskeyLoginInput struct {
	Credential passkeys.Credential `json:"credential" validate:"required"`
	Remember   bool                `json:"remember,omitzero"`
}

// PasskeyLogin logs a browser in.
func PasskeyLogin(ctx context.Context, in PasskeyLoginInput) (models.User, core.NoErrors) {
	user, err := passkeys.Verify[models.User](ctx, in.Credential)
	if err != nil {
		return models.User{}, err
	}
	err = auth.Login(ctx, user, in.Remember)
	return *user, err
}

// UserInput is the input of a command that needs only the logged-in user.
type UserInput struct {
	User models.User `ext:"auth"`
}

// Me returns the logged-in user.
func Me(_ context.Context, in UserInput) (models.User, core.NoErrors) { return in.User, nil }

// PasskeyConfirmOptions starts a confirmation.
func PasskeyConfirmOptions(ctx context.Context, in UserInput) (passkeys.Options, core.NoErrors) {
	options, err := passkeys.ConfirmOptions(ctx, &in.User)
	return options, err
}

// PasskeyConfirmInput is the input of PasskeyConfirm.
type PasskeyConfirmInput struct {
	User       models.User         `ext:"auth"`
	Credential passkeys.Credential `json:"credential" validate:"required"`
	Remember   bool                `json:"remember,omitzero"` // the npm client always sends it
}

// Status tells the frontend what happened, as laravel/passkeys does.
type Status struct {
	Status string `json:"status"`
}

// PasskeyConfirm takes a passkey instead of the password.
func PasskeyConfirm(ctx context.Context, in PasskeyConfirmInput) (Status, core.NoErrors) {
	err := passkeys.Confirm(ctx, &in.User, in.Credential)
	return Status{"passkey-confirmed"}, err
}

// PasskeyOptions starts the registration of a passkey.
func PasskeyOptions(ctx context.Context, in UserInput) (passkeys.Options, core.NoErrors) {
	options, err := passkeys.RegisterOptions(ctx, &in.User)
	return options, err
}

// AddPasskeyInput is the input of AddPasskey.
type AddPasskeyInput struct {
	User       models.User         `ext:"auth"`
	Name       string              `json:"name" validate:"required,max=255"`
	Credential passkeys.Credential `json:"credential" validate:"required"`
}

// AddPasskey stores a passkey.
func AddPasskey(ctx context.Context, in AddPasskeyInput) (passkeys.Passkey, core.NoErrors) {
	passkey, err := passkeys.Register(ctx, &in.User, in.Name, in.Credential)
	return passkey, err
}

// Passkeys lists the passkeys of the user.
func Passkeys(ctx context.Context, in UserInput) ([]passkeys.Passkey, core.NoErrors) {
	list, err := passkeys.List(ctx, &in.User)
	return list, err
}

// DeletePasskeyInput is the input of DeletePasskey.
type DeletePasskeyInput struct {
	User models.User `ext:"auth"`
	ID   int64       `json:"id"`
}

// DeletePasskey removes a passkey.
func DeletePasskey(ctx context.Context, in DeletePasskeyInput) (Status, core.NoErrors) {
	err := passkeys.Delete(ctx, &in.User, in.ID)
	return Status{"passkey-deleted"}, err
}
