// Package testhook gives auth/authtest what origo/auth does not export.
package testhook

import "time"

// PasswordConfirmed is the ctx key of the ID of a user whose password counts as confirmed.
type PasswordConfirmed struct{}

// TwoFactorCode returns the code an authenticator app with secret shows at now. origo/auth
// sets it.
var TwoFactorCode func(secret string, now time.Time) (string, error)
