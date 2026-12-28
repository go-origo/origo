// Package accounts holds the commands of the logins with a provider.
package accounts

import (
	"cmp"
	"context"
	"errors"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/auth"
	"github.com/go-origo/origo/auth/social"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/model"

	"github.com/go-origo/origo/auth/internal/authe2e/models"
)

// Google sends the browser to Google.
func Google(ctx context.Context, _ core.NoInput) (core.Redirect, core.NoErrors) {
	to, err := social.Redirect(ctx, "google")
	return to, err
}

var (
	errNoEmail    = errors.New("accounts: the provider did not verify the e-mail")
	errEmailTaken = errors.New("accounts: the e-mail has an account")
)

// GoogleCallback logs in who comes back from Google, and creates their account the first
// time.
func GoogleCallback(ctx context.Context, in social.Callback) (core.Redirect, core.NoErrors) {
	profile, err := social.User(ctx, "google", in)
	if errors.Is(err, social.ErrDenied) || errors.Is(err, social.ErrInvalidState) {
		return toFrontend(ctx, "/login?error=canceled")
	}
	if err != nil {
		return core.Redirect{}, err
	}
	user, err := userOf(ctx, profile)
	switch {
	case errors.Is(err, errNoEmail):
		return toFrontend(ctx, "/login?error=email_not_verified")
	case errors.Is(err, errEmailTaken):
		return toFrontend(ctx, "/login?error=email_taken")
	case err != nil:
		return core.Redirect{}, err
	}
	if err := auth.Login(ctx, user, false); err != nil {
		return core.Redirect{}, err
	}
	return toFrontend(ctx, "/home")
}

func toFrontend(ctx context.Context, path string) (core.Redirect, core.NoErrors) {
	url, err := origo.FrontendURL(ctx, path)
	return core.Redirect{URL: url}, err
}

// userOf finds the user by provider and ID. It never logs in to an account that was made
// another way because the e-mail is the same.
func userOf(ctx context.Context, profile *social.Profile) (*models.User, error) {
	user, err := find(ctx, profile)
	if !errors.Is(err, db.ErrNotFound) {
		return user, err
	}
	created, err := create(ctx, profile)
	if errors.Is(err, errEmailTaken) {
		// Another first login of the same person may have made the account meanwhile.
		if user, findErr := find(ctx, profile); !errors.Is(findErr, db.ErrNotFound) {
			return user, findErr
		}
	}
	return created, err
}

func find(ctx context.Context, profile *social.Profile) (*models.User, error) {
	account, err := model.Query[models.SocialAccount]().
		Where(db.Eq("provider", profile.Provider), db.Eq("provider_id", profile.ID)).First(ctx)
	if err != nil {
		return nil, err
	}
	user, err := model.Find[models.User](ctx, account.UserID)
	return &user, err
}

func create(ctx context.Context, profile *social.Profile) (*models.User, error) {
	email := profile.VerifiedEmail()
	if email == "" {
		return nil, errNoEmail
	}
	user := models.User{Name: cmp.Or(profile.Name, email), Email: email}
	err := db.Transaction(ctx, func(ctx context.Context) error {
		if err := model.Create(ctx, &user); errors.Is(err, db.ErrConflict) {
			return errEmailTaken
		} else if err != nil {
			return err
		}
		return model.Create(ctx, &models.SocialAccount{UserID: user.ID, Provider: profile.Provider, ProviderID: profile.ID})
	})
	return &user, err
}
