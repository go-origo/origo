// Package models declares the database models of the app.
package models

import (
	"strconv"
	"time"

	"github.com/go-origo/origo/auth/social"
)

// User is a row of the users table.
type User struct {
	ID              int64      `json:"id"`
	Name            string     `json:"name"`
	Email           string     `json:"email"`
	EmailVerifiedAt *time.Time `json:"email_verified_at,omitempty"`
	Password        string     `json:"-"`
	RememberToken   *string    `json:"-"`
	APIToken        *string    `json:"-"` // the SHA-256 of the token
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
}

// AuthIdentifier implements auth.Authenticatable.
func (u User) AuthIdentifier() string { return strconv.FormatInt(u.ID, 10) }

// AuthPassword implements auth.Authenticatable.
func (u User) AuthPassword() string { return u.Password }

// AuthRememberToken implements auth.Authenticatable.
func (u User) AuthRememberToken() string {
	if u.RememberToken == nil {
		return ""
	}
	return *u.RememberToken
}

// EmailForVerification implements auth.MustVerifyEmail.
func (u User) EmailForVerification() string { return u.Email }

// HasVerifiedEmail implements auth.MustVerifyEmail.
func (u User) HasVerifiedEmail() bool { return u.EmailVerifiedAt != nil }

// Post is a row of the posts table.
type Post struct {
	ID        int64     `json:"id"`
	UserID    int64     `json:"user_id"`
	Title     string    `json:"title"`
	Draft     bool      `json:"draft"`
	CreatedAt time.Time `json:"-"`
	UpdatedAt time.Time `json:"-"`
}

// SocialAccount is a row of the social_accounts table: the account of a user at a login
// provider.
type SocialAccount struct {
	ID         int64           `json:"-"`
	UserID     int64           `json:"-"`
	Provider   social.Provider `json:"-"`
	ProviderID string          `json:"-"`
	CreatedAt  time.Time       `json:"-"`
	UpdatedAt  time.Time       `json:"-"`
}
