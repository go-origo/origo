// Package posts holds the commands of posts.
package posts

import (
	"context"
	"errors"

	"github.com/go-origo/origo/auth"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/model"

	"github.com/go-origo/origo/auth/internal/authe2e/models"
	"github.com/go-origo/origo/auth/internal/authe2e/policies"
)

func find(ctx context.Context, id int64) (*models.Post, error) {
	post, err := model.Find[models.Post](ctx, id)
	if errors.Is(err, db.ErrNotFound) {
		return nil, auth.DenyAsNotFound()
	}
	return &post, err
}

// CreateInput is the input of Create.
type CreateInput struct {
	User  models.User `ext:"auth"`
	Title string      `json:"title" validate:"required"`
	Draft bool        `json:"draft"`
}

// Create writes a post of the logged-in user.
func Create(ctx context.Context, in CreateInput) (models.Post, core.NoErrors) {
	post := models.Post{UserID: in.User.ID, Title: in.Title, Draft: in.Draft}
	err := model.Create(ctx, &post)
	return post, err
}

// RenameInput is the input of Rename.
type RenameInput struct {
	ID    int64  `json:"id" validate:"min=1"`
	Title string `json:"title" validate:"required"`
}

// Rename changes the title of a post. It is behind WithAuth.
func Rename(ctx context.Context, in RenameInput) (models.Post, core.NoErrors) {
	post, err := find(ctx, in.ID)
	if err != nil {
		return models.Post{}, err
	}
	if err := auth.Authorize(ctx, policies.UpdatePost(post)); err != nil {
		return models.Post{}, err
	}
	err = model.Update(ctx, post, db.Values{"title": in.Title})
	return *post, err
}

// GetInput is the input of Get. User is nil for a guest.
type GetInput struct {
	User *models.User `ext:"auth"`
	ID   int64        `json:"id" validate:"min=1"`
}

// Shown is a post and what the caller may do with it.
type Shown struct {
	models.Post
	Viewer    string `json:"viewer"`
	CanUpdate bool   `json:"can_update"`
}

// Get returns a post, to guests too.
func Get(ctx context.Context, in GetInput) (Shown, core.NoErrors) {
	post, err := find(ctx, in.ID)
	if err != nil {
		return Shown{}, err
	}
	if err := auth.AuthorizeFor(ctx, in.User, policies.ViewPost(post)); err != nil {
		return Shown{}, err
	}
	can, err := auth.Can(ctx, policies.UpdatePost(post))
	return Shown{*post, auth.ID(ctx), can}, err
}
