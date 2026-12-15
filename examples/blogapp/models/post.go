// Package models declares the database models of the app.
package models

import "time"

// Post is a row of the posts table.
type Post struct {
	ID        int64
	Title     string
	CreatedAt time.Time
	UpdatedAt time.Time
}
