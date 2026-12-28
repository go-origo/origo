// Package tokens holds the commands of personal access tokens.
package tokens

import (
	"context"
	"slices"
	"time"

	"github.com/go-origo/origo/auth"
	"github.com/go-origo/origo/core"

	"github.com/go-origo/origo/auth/internal/authe2e/models"
)

// Scopes are what a token may be limited to.
var Scopes = []string{"orders:read", "orders:write"}

// CreateInput is the input of Create.
type CreateInput struct {
	User   models.User `ext:"auth"`
	Name   string      `json:"name" validate:"required,max=100"`
	Scopes []string    `json:"scopes" validate:"required,min=1"`
}

// Validate checks the scopes.
func (in CreateInput) Validate(context.Context) error {
	if slices.ContainsFunc(in.Scopes, func(s string) bool { return !slices.Contains(Scopes, s) }) {
		return core.FieldError{Field: "scopes", Message: "has a scope that does not exist"}
	}
	return nil
}

// CreateOutput is a new token.
type CreateOutput struct {
	Token string `json:"token"`
}

// Create makes a token and shows it once.
func Create(ctx context.Context, in CreateInput) (CreateOutput, core.NoErrors) {
	token, err := auth.CreateToken(ctx, &in.User, in.Name,
		auth.WithScopes(in.Scopes...), auth.ExpiresIn(90*24*time.Hour))
	if err != nil {
		return CreateOutput{}, err
	}
	return CreateOutput{Token: token.PlainText()}, nil
}

// DeviceInput is the input of Device.
type DeviceInput struct {
	Email    string `json:"email" validate:"required"`
	Password string `json:"password" validate:"required"`
	Device   string `json:"device" validate:"required,max=100"`
}

// Device is the login of a mobile app: a password in, a token out.
func Device(ctx context.Context, in DeviceInput) (CreateOutput, core.NoErrors) {
	user, err := auth.Validate[models.User](ctx, in.Email, in.Password)
	if err != nil {
		return CreateOutput{}, err
	}
	if user == nil {
		return CreateOutput{}, core.ValidationErrors(core.FieldError{Field: "email", Message: "These credentials do not match our records."})
	}
	token, err := auth.CreateToken(ctx, user, in.Device)
	if err != nil {
		return CreateOutput{}, err
	}
	return CreateOutput{Token: token.PlainText()}, nil
}

// ListInput is the input of List and RevokeAll.
type ListInput struct {
	User models.User `ext:"auth"`
}

// List returns the tokens of the user.
func List(ctx context.Context, in ListInput) ([]auth.PersonalAccessToken, core.NoErrors) {
	tokens, err := auth.Tokens(ctx, &in.User)
	return tokens, err
}

// NotFound is the failure for a token that does not exist or is someone else's.
type NotFound struct {
	core.NotFound[NotFound] `message:"No such token."`
}

// RevokeInput is the input of Revoke.
type RevokeInput struct {
	User models.User `ext:"auth"`
	ID   int64       `json:"id"`
}

// Revoke ends a token of the user.
func Revoke(ctx context.Context, in RevokeInput) (core.NoOutput, core.Err[NotFound]) {
	token, err := auth.FindToken(ctx, &in.User, in.ID)
	if err != nil {
		return core.NoOutput{}, err
	}
	if token == nil {
		return core.NoOutput{}, NotFound{}
	}
	err = token.Revoke(ctx)
	return core.NoOutput{}, err
}

// RevokeCurrent is the logout of a mobile app. It is behind WithAuth.
func RevokeCurrent(ctx context.Context, _ core.NoInput) (core.NoOutput, core.Err[NotFound]) {
	token := auth.CurrentToken(ctx)
	if token == nil {
		return core.NoOutput{}, NotFound{}
	}
	err := token.Revoke(ctx)
	return core.NoOutput{}, err
}

// RevokedOutput counts the tokens RevokeAll ended.
type RevokedOutput struct {
	Revoked int64 `json:"revoked"`
}

// RevokeAll ends every token of the user.
func RevokeAll(ctx context.Context, in ListInput) (RevokedOutput, core.NoErrors) {
	revoked, err := auth.RevokeAllTokens(ctx, &in.User)
	return RevokedOutput{revoked}, err
}
