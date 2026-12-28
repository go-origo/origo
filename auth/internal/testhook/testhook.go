// Package testhook gives auth/authtest what origo/auth does not export.
package testhook

import "time"

// PasswordConfirmed is the ctx key of the ID of a user whose password counts as confirmed.
type PasswordConfirmed struct{}

// Scopes is the ctx key of a Limit.
type Scopes struct{}

// Limit is the scopes User has, as if a token of theirs made the call.
type Limit struct {
	User   string
	Scopes []string
}

// TwoFactorCode returns the code an authenticator app with secret shows at now. origo/auth
// sets it.
var TwoFactorCode func(secret string, now time.Time) (string, error)
