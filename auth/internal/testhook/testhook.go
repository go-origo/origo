// Package testhook lets auth/authtest confirm a password without origo/auth exporting a
// way to do it.
package testhook

// PasswordConfirmed is the ctx key of the ID of a user whose password counts as confirmed.
type PasswordConfirmed struct{}
