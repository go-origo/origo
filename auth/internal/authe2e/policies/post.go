// Package policies says who may do what.
package policies

import (
	"context"

	"github.com/go-origo/origo/auth"

	"github.com/go-origo/origo/auth/internal/authe2e/models"
)

// UpdatePost allows the author.
func UpdatePost(post *models.Post) auth.Ability[models.User] {
	return func(_ context.Context, user *models.User) error {
		if user.ID != post.UserID {
			return auth.Deny("You do not own this post.")
		}
		return nil
	}
}

// ViewPost shows a draft to its author only, and other posts to guests too.
func ViewPost(post *models.Post) auth.GuestAbility[models.User] {
	return func(_ context.Context, user *models.User) error {
		if post.Draft && (user == nil || user.ID != post.UserID) {
			return auth.DenyAsNotFound()
		}
		return nil
	}
}
