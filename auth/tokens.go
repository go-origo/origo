package auth

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"time"

	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/model"
	"github.com/go-origo/origo/database/schema"
	"github.com/go-origo/origo/internal/channel"
)

const tokensTable = "personal_access_tokens"

// touchEvery is how often last_used_at of a token in use is written.
const touchEvery = time.Minute

// CreateTokensTable creates the personal_access_tokens table for users with integer IDs in
// a table named users. Run it as a migration after theirs:
//
//	{Name: "2027_01_05_090100_create_personal_access_tokens_table", Run: auth.CreateTokensTable},
//
// For other users write the migration out, with a user_id column that fits their ID.
func CreateTokensTable(ctx context.Context) error {
	return schema.Create(ctx, tokensTable, func(t *schema.Blueprint) {
		t.ID()
		t.ForeignID("user_id").Constrained().CascadeOnDelete()
		t.String("name")
		t.String("token", 64)
		t.Text("scopes")
		t.Timestamp("created_at")
		t.Timestamp("last_used_at").Nullable()
		t.Timestamp("expires_at").Nullable()
		t.Index("user_id")
		t.Index("expires_at")
	})
}

// PersonalAccessToken describes a token, without its secret or its hash, so a command may
// return it.
type PersonalAccessToken struct {
	ID         int64      `json:"id"`
	Name       string     `json:"name"`
	Scopes     []string   `json:"scopes"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at"` // written at most once a minute
	ExpiresAt  *time.Time `json:"expires_at"`

	// What Revoke deletes, also when the caller edits or decodes ID.
	id    int64
	owner string
}

// Can reports whether the token has scope. It does not look at the expiry.
func (t PersonalAccessToken) Can(scope string) bool { return hasScope(t.Scopes, scope) }

// Revoke deletes the token and closes the WebSocket connections opened with it, after the
// commit in a db.Transaction. Revoking it again succeeds.
func (t PersonalAccessToken) Revoke(ctx context.Context) error {
	if t.id == 0 {
		return errors.New("auth: load the token with FindToken before revoking it")
	}
	if _, err := ownedTokens(t.owner).Where(db.Eq("id", t.id)).Delete(ctx); err != nil {
		return err
	}
	return closeConnections(ctx, tokenConnections(t.id))
}

// NewAccessToken is a token CreateToken just made, with the text the client sends.
type NewAccessToken struct {
	Token     PersonalAccessToken `json:"token"`
	plainText string
}

// PlainText returns the token for the client. Show it once: the database holds only its
// hash, and it is left out of logs and JSON.
func (t NewAccessToken) PlainText() string { return t.plainText }

// String implements fmt.Stringer without the token.
func (NewAccessToken) String() string { return "[REDACTED]" }

// GoString implements fmt.GoStringer without the token.
func (t NewAccessToken) GoString() string { return t.String() }

// LogValue implements slog.LogValuer without the token.
func (t NewAccessToken) LogValue() slog.Value { return slog.AnyValue(t.Token) }

// TokenOption changes CreateToken: WithScopes or ExpiresIn.
type TokenOption func(*tokenOptions)

type tokenOptions struct {
	scopes   []string
	lifetime *time.Duration
}

// WithScopes limits what a token may do to scopes, names of the app that RequireScopes
// and TokenCan compare as they are. "*" is every scope, and an empty list none. A command
// takes the token whatever its scopes, unless it asks for one with RequireScopes,
// RequireAnyScope or TokenCan.
func WithScopes(scopes ...string) TokenOption {
	if slices.Contains(scopes, "*") {
		scopes = []string{"*"}
	} else {
		scopes = append([]string{}, scopes...)
		slices.Sort(scopes)
		scopes = slices.Compact(scopes)
	}
	return func(o *tokenOptions) { o.scopes = slices.Clone(scopes) }
}

// ExpiresIn ends a token after lifetime. Zero ends it at once.
func ExpiresIn(lifetime time.Duration) TokenOption {
	return func(o *tokenOptions) { o.lifetime = &lifetime }
}

// CreateToken makes a token with which a script, a mobile app or another server calls the
// app as user, in the header "Authorization: Bearer <token>":
//
//	token, err := auth.CreateToken(ctx, &in.User, in.Name,
//		auth.WithScopes(in.Scopes...), auth.ExpiresIn(90*24*time.Hour))
//	if err != nil {
//		return CreateOutput{}, err
//	}
//	return CreateOutput{Token: token.PlainText()}, nil // shown once
//
// Without options a token has every scope and never expires, as in Laravel for Go: pass both,
// so that a leaked one does less, for less long. Check scopes that a client sends against
// those the app has, in the Validate method of the input. A new password does not end the
// user's tokens: see RevokeAllTokens.
//
// Put the command, and those that list and revoke tokens, behind Auth.RequirePassword, which
// no caller with a token passes, so that a token can't make others or end them.
func CreateToken[U Authenticatable](ctx context.Context, user *U, name string, options ...TokenOption) (*NewAccessToken, error) {
	st, err := tokensOf[U](ctx)
	if err != nil {
		return nil, err
	}
	if user == nil {
		return nil, errors.New("auth: CreateToken needs a user, not nil")
	}
	o := tokenOptions{scopes: []string{"*"}}
	for _, option := range options {
		option(&o)
	}
	now, secret := tokenTime(core.Now(ctx)), newTokenSecret()
	row := storedToken{
		UserID: (*user).AuthIdentifier(), Name: name, Token: tokenDigest(st.cfg.TokenPrefix, secret),
		Scopes: o.scopes, CreatedAt: now,
	}
	if o.lifetime != nil {
		row.ExpiresAt = new(now.Add(*o.lifetime))
	}
	if err := model.Create(ctx, &row); err != nil {
		return nil, err
	}
	return &NewAccessToken{Token: row.record(), plainText: formatToken(st.cfg.TokenPrefix, row.ID, secret)}, nil
}

// Tokens returns the tokens of user, oldest first, the expired ones too.
func Tokens[U Authenticatable](ctx context.Context, user *U) ([]PersonalAccessToken, error) {
	if _, err := tokensOf[U](ctx); err != nil {
		return nil, err
	}
	var stored []storedToken
	if err := rows(ownedTokens((*user).AuthIdentifier())).OrderBy("id").Get(ctx, &stored); err != nil {
		return nil, err
	}
	tokens := make([]PersonalAccessToken, len(stored))
	for i, row := range stored {
		tokens[i] = row.record()
	}
	return tokens, nil
}

// FindToken returns the token of user with this ID, or nil, nil when there is none or it
// is someone else's.
func FindToken[U Authenticatable](ctx context.Context, user *U, id int64) (*PersonalAccessToken, error) {
	if _, err := tokensOf[U](ctx); err != nil {
		return nil, err
	}
	var row storedToken
	err := rows(ownedTokens((*user).AuthIdentifier())).Where(db.Eq("id", id)).First(ctx, &row)
	if errors.Is(err, db.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return new(row.record()), nil
}

// RevokeAllTokens revokes every token of user, such as after a stolen password, and
// returns how many there were.
func RevokeAllTokens[U Authenticatable](ctx context.Context, user *U) (int64, error) {
	if _, err := tokensOf[U](ctx); err != nil {
		return 0, err
	}
	owned := ownedTokens((*user).AuthIdentifier())
	var ids []int64
	var deleted int64
	err := db.Transaction(ctx, func(ctx context.Context) (err error) {
		if ids, err = db.Pluck[int64](ctx, owned, "id"); err != nil {
			return err
		}
		deleted, err = owned.Delete(ctx)
		return err
	})
	if err != nil {
		return 0, err
	}
	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = tokenConnections(id)
	}
	return deleted, closeConnections(ctx, keys...)
}

// PruneTokens deletes the tokens that expired more than expired ago and returns how many
// there were. They stopped working already and only take space. The command
// auth:prune-tokens, which every app with Auth has, does it from a shell for those that
// expired more than 24 hours ago, or --hours of them; this is for a cron job:
//
//	a.CRON("@daily").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
//		_, err := auth.PruneTokens(ctx, 24*time.Hour)
//		return core.NoOutput{}, err
//	})
func PruneTokens(ctx context.Context, expired time.Duration) (int64, error) {
	return db.Table(tokensTable).Where(db.LT("expires_at", core.Now(ctx).Add(-expired))).Delete(ctx)
}

// storedToken is a row of the table.
type storedToken struct {
	ID         int64
	UserID     string
	Name       string
	Token      string   // the hash
	Scopes     []string `db:",json"`
	CreatedAt  time.Time
	LastUsedAt *time.Time
	ExpiresAt  *time.Time
}

// TableName implements the interface of database/model.
func (storedToken) TableName() string { return tokensTable }

func (row storedToken) record() PersonalAccessToken {
	return PersonalAccessToken{
		ID: row.ID, Name: row.Name, Scopes: row.Scopes, CreatedAt: row.CreatedAt,
		LastUsedAt: row.LastUsedAt, ExpiresAt: row.ExpiresAt, id: row.ID, owner: row.UserID,
	}
}

func ownedTokens(owner string) db.Builder {
	return db.Table(tokensTable).Where(db.Eq("user_id", owner))
}

// rows selects what storedToken holds: the app's own table may have more.
func rows(q db.Builder) db.Builder {
	return q.Select("id", "user_id", "name", "token", "scopes", "created_at", "last_used_at", "expires_at")
}

// tokenTime rounds to what PostgreSQL keeps, so that a new token equals the stored one.
func tokenTime(t time.Time) time.Time { return t.UTC().Truncate(time.Microsecond) }

func tokensOf[U Authenticatable](ctx context.Context) (*state, error) {
	st, err := module.From(ctx)
	if err != nil {
		return nil, err
	}
	if !st.cfg.Tokens {
		return nil, errors.New("auth: personal access tokens are off: set AUTH_TOKENS=true, or auth.Config.Tokens in bootstrap")
	}
	_, err = usersOf[U](ctx)
	return st, err
}

// findBearer returns the token and the user of a credential, or nil for one that is
// malformed, unknown, revoked or expired, or whose user is gone.
func findBearer[U Authenticatable](ctx context.Context, users Users[U], bearer string) (*PersonalAccessToken, *U, error) {
	id, digest := parseToken(bearer)
	if id == 0 {
		return nil, nil, nil
	}
	var row storedToken
	err := rows(db.Table(tokensTable)).Where(db.Eq("id", id)).First(ctx, &row)
	if errors.Is(err, db.ErrNotFound) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if !equal(digest, row.Token) || row.ExpiresAt != nil && !core.Now(ctx).Before(*row.ExpiresAt) {
		return nil, nil, nil
	}
	user, err := Found(users.Find(ctx, row.UserID))
	if err != nil || user == nil {
		return nil, nil, err
	}
	return new(row.record()), user, nil
}

// authenticate finds the user of an Authorization header. Another scheme than Bearer is a
// guest's.
func (g *guard[U]) authenticate(ctx context.Context, header string) error {
	bearer := credential(header)
	if bearer == "" {
		return nil
	}
	token, user, err := findBearer(ctx, g.users, bearer)
	if err != nil {
		return err
	}
	if token != nil {
		token.touch(ctx)
	}
	g.mu.Lock()
	g.user, g.accessToken, g.refused = user, token, token == nil
	g.mu.Unlock()
	if user != nil {
		dispatch(ctx, UserAuthenticated[U]{User: *user})
	}
	return nil
}

// touch records that the token is in use. Of concurrent calls only one writes.
func (t *PersonalAccessToken) touch(ctx context.Context) {
	now := tokenTime(core.Now(ctx))
	if t.LastUsedAt != nil && now.Sub(*t.LastUsedAt) < touchEvery {
		return
	}
	updated, err := db.Table(tokensTable).
		Where(db.Eq("id", t.id), db.Or(db.IsNull("last_used_at"), db.LTE("last_used_at", now.Add(-touchEvery)))).
		Update(ctx, db.Values{"last_used_at": now})
	if err != nil {
		slog.ErrorContext(ctx, "auth: the last use of a token can't be stored", "token_id", t.id, "error", err)
	}
	if updated > 0 {
		t.LastUsedAt = &now
	}
}

// tokenSession is the ID a connection opened with a token has for the ws channel. Those of
// sessions are hashes.
func tokenSession(id int64) string { return "token:" + strconv.FormatInt(id, 10) }

func tokenConnections(id int64) string { return channel.SessionConnections(tokenSession(id)) }

// closeConnections closes the WebSocket connections with keys, after the commit in a
// db.Transaction. Call it after what opened them ended: a client reconnects at once, and must
// then be refused.
func closeConnections(ctx context.Context, keys ...string) error {
	return db.AfterCommit(ctx, func(ctx context.Context) error {
		v, _ := core.AppValue(ctx, channel.CloseConnectionsKey{})
		closeKey, ok := v.(func(context.Context, string) error)
		if !ok {
			return nil
		}
		for _, key := range keys {
			// No failure of the caller, whose change is made: the minute check finds what this
			// missed.
			if err := closeKey(ctx, key); err != nil {
				slog.ErrorContext(ctx, "auth: closing WebSocket connections", "key", key, "error", err)
			}
		}
		return nil
	})
}
