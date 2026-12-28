// Package users holds the commands of accounts and logins.
package users

import (
	"context"
	"errors"

	"github.com/go-origo/origo/auth"
	"github.com/go-origo/origo/cache"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/model"
	"github.com/go-origo/origo/hash"

	"github.com/go-origo/origo/auth/internal/authe2e/models"
)

// RegisterInput is the input of Register.
type RegisterInput struct {
	Name     string `json:"name" validate:"required"`
	Email    string `json:"email" validate:"required,email"`
	Password string `json:"password" validate:"required,min=8"`
}

// EmailTaken is the failure of an email that already has an account.
type EmailTaken struct{ core.Conflict[EmailTaken] }

// Register creates an account and logs it in.
func Register(ctx context.Context, in RegisterInput) (models.User, core.Err[EmailTaken]) {
	hashed, err := hash.Make(ctx, in.Password)
	if err != nil {
		return models.User{}, err
	}
	user := models.User{Name: in.Name, Email: in.Email, Password: hashed}
	if err := model.Create(ctx, &user); errors.Is(err, db.ErrConflict) {
		return models.User{}, EmailTaken{}
	} else if err != nil {
		return models.User{}, err
	}
	if err := auth.Event[auth.Registered[models.User]]().Dispatch(ctx, auth.Registered[models.User]{User: user}); err != nil {
		return models.User{}, err
	}
	err = auth.Login(ctx, &user, false)
	return user, err
}

// LoginInput is the input of Login.
type LoginInput struct {
	Email    string `json:"email" validate:"required"`
	Password string `json:"password" validate:"required"`
	Remember bool   `json:"remember"`
}

// Login logs a browser in.
func Login(ctx context.Context, in LoginInput) (models.User, core.Err[cache.TooManyAttempts]) {
	if err := auth.Attempt(ctx, in.Email, in.Password, in.Remember); err != nil {
		return models.User{}, err
	}
	return *auth.User[models.User](ctx), nil
}

// MeInput is the input of Me.
type MeInput struct {
	User models.User `ext:"auth"`
}

// Me returns the logged-in user.
func Me(_ context.Context, in MeInput) (models.User, core.NoErrors) { return in.User, nil }

// Logout logs the user out, and ends their remember cookies on every device.
func Logout(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
	err := auth.Logout(ctx)
	return core.NoOutput{}, err
}

// LogoutDevice logs the user out of this device only.
func LogoutDevice(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
	err := auth.LogoutCurrentDevice(ctx)
	return core.NoOutput{}, err
}

// LogoutOthersInput is the input of LogoutOthers.
type LogoutOthersInput struct {
	Password string `json:"password" validate:"required"`
}

// LogoutOthers logs the user out of every other device.
func LogoutOthers(ctx context.Context, in LogoutOthersInput) (core.NoOutput, core.Err[cache.TooManyAttempts]) {
	err := auth.LogoutOtherDevices(ctx, in.Password)
	return core.NoOutput{}, err
}

// UpdatePasswordInput is the input of UpdatePassword.
type UpdatePasswordInput struct {
	CurrentPassword string `json:"current_password" validate:"required"`
	Password        string `json:"password" validate:"required,min=8"`
}

// Validate checks the current password.
func (in UpdatePasswordInput) Validate(ctx context.Context) error {
	return auth.CurrentPassword(ctx, "current_password", in.CurrentPassword)
}

// UpdatePassword changes the password and logs every other device out.
func UpdatePassword(ctx context.Context, in UpdatePasswordInput) (core.NoOutput, core.Err[cache.TooManyAttempts]) {
	err := auth.UpdatePassword(ctx, in.Password)
	return core.NoOutput{}, err
}
