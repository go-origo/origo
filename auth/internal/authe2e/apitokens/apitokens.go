// Package apitokens is the app's own token guard.
package apitokens

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/go-origo/origo/auth"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/model"

	"github.com/go-origo/origo/auth/internal/authe2e/models"
)

// Token is where clients send their token.
type Token struct {
	Header string `http:"header=Authorization" ws:"header=Authorization" mcp:"header=Authorization" cli:"flag=token"`
}

// Hash is what the users table keeps of a token.
func Hash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// User finds the user of the token, or nil.
func User(ctx context.Context, in Token) (*models.User, error) {
	token := strings.TrimPrefix(in.Header, "Bearer ")
	if token == "" {
		return nil, nil
	}
	user, err := model.Query[models.User]().Where(db.Eq("api_token", Hash(token))).First(ctx)
	return auth.Found(&user, err)
}
