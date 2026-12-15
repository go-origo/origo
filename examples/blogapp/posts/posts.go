// Package posts holds the commands that create, read, list, change and
// delete models.Post records. make:resource wrote them as a
// starting point: change their inputs, outputs and rules as the app needs.
package posts

import (
	"context"
	"errors"
	"time"

	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/model"

	"github.com/go-origo/origo/examples/blogapp/models"
)

// Post is a post as clients see it.
type Post struct {
	ID        int64     `json:"id"`
	Title     string    `json:"title"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func view(m models.Post) Post {
	return Post{
		ID:        m.ID,
		Title:     m.Title,
		CreatedAt: m.CreatedAt,
		UpdatedAt: m.UpdatedAt,
	}
}

// NotFound is the failure of a post id that names no record.
type NotFound struct {
	core.NotFound[NotFound] `message:"post not found"`
}

// find returns the record of id, or NotFound.
func find(ctx context.Context, id int64) (models.Post, error) {
	m, err := model.Find[models.Post](ctx, id)
	if errors.Is(err, db.ErrNotFound) {
		return m, NotFound{}
	}
	return m, err
}

// CreateInput is the input of Create.
type CreateInput struct {
	Title string `json:"title" validate:"required,max=255"`
}

// Create creates a post.
func Create(ctx context.Context, in CreateInput) (Post, core.NoErrors) {
	m := models.Post{
		Title: in.Title,
	}
	if err := model.Create(ctx, &m); err != nil {
		return Post{}, err
	}
	return view(m), nil
}

// GetInput is the input of Get.
type GetInput struct {
	ID int64 `json:"id" validate:"min=1"`
}

// Get returns a post.
func Get(ctx context.Context, in GetInput) (Post, core.Err[NotFound]) {
	m, err := find(ctx, in.ID)
	if err != nil {
		return Post{}, err
	}
	return view(m), nil
}

// ListInput is the input of List.
type ListInput struct {
	Page    int `json:"page" validate:"min=0"`
	PerPage int `json:"per_page" validate:"min=0,max=100"`
}

// Page is one page of posts.
type Page struct {
	Data     []Post `json:"data"`
	Page     int    `json:"page"`
	PerPage  int    `json:"per_page"`
	Total    int64  `json:"total"`
	LastPage int64  `json:"last_page"`
}

// List lists the posts by id, a page at a time: page 1 of 20 by default.
func List(ctx context.Context, in ListInput) (Page, core.NoErrors) {
	page, size := max(in.Page, 1), in.PerPage
	if size == 0 {
		size = 20
	}
	p, err := model.Query[models.Post]().OrderBy("id").Paginate(ctx, db.Page(page, size))
	if err != nil {
		return Page{}, err
	}
	out := Page{Data: make([]Post, len(p.Data)), Page: p.CurrentPage, PerPage: p.PerPage, Total: p.Total, LastPage: p.LastPage}
	for i, m := range p.Data {
		out.Data[i] = view(m)
	}
	return out, nil
}

// UpdateInput is the input of Update: a field it omits keeps its value.
type UpdateInput struct {
	ID    int64                  `json:"id" validate:"min=1"`
	Title core.Sometimes[string] `json:"title"`
}

// patch names the columns Update writes.
type patch struct {
	Title core.Sometimes[string] `db:"title"`
}

// Update changes the fields of a post that the input gives.
func Update(ctx context.Context, in UpdateInput) (Post, core.Err[NotFound]) {
	m, err := find(ctx, in.ID)
	if err != nil {
		return Post{}, err
	}
	if err := model.Patch(ctx, &m, patch{Title: in.Title}); err != nil {
		return Post{}, err
	}
	return view(m), nil
}

// DeleteInput is the input of Delete.
type DeleteInput struct {
	ID int64 `json:"id" validate:"min=1"`
}

// Delete deletes a post.
func Delete(ctx context.Context, in DeleteInput) (core.NoOutput, core.Err[NotFound]) {
	m, err := find(ctx, in.ID)
	if err != nil {
		return core.NoOutput{}, err
	}
	if err := model.Delete(ctx, &m); err != nil {
		return core.NoOutput{}, err
	}
	return core.NoOutput{}, nil
}
