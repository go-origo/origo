// Package testhook lets auth/authtest confirm a password and limit scopes without
// origo/auth exporting a way to do it.
package testhook

// PasswordConfirmed is the ctx key of the ID of a user whose password counts as confirmed.
type PasswordConfirmed struct{}

// Scopes is the ctx key of a Limit.
type Scopes struct{}

// Limit is the scopes User has, as if a token of theirs made the call.
type Limit struct {
	User   string
	Scopes []string
}
