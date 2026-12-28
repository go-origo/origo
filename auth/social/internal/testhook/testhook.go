// Package testhook lets auth/social/socialtest replace the providers without auth/social
// exporting a way to do it.
package testhook

import "context"

// Fake is set by package social. It makes login answer for the providers of cfg, a
// *social.Config: with a *social.Profile, or with an error.
var Fake func(cfg any, login func(provider string) (any, error))

// Login is set by package social. It logs in with provider, a social.OAuth2, outside an
// app, and returns a *social.Profile. visit gets the address of the login page and returns
// the code.
var Login func(ctx context.Context, provider any, callbackURL string, visit func(authorizeURL string) (code string)) (any, error)
