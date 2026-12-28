package auth

import (
	"context"
	"errors"
	"maps"
	"strings"
	"sync"
	"time"

	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/schema"
	"github.com/go-origo/origo/internal/dbmeta"
)

const defaultResetTable = "password_reset_tokens"

// ResetTokenRecord is a password reset token as ResetTokens keeps it.
type ResetTokenRecord struct {
	// UserID is the user the token is for.
	UserID string
	// Email is the address the token was asked for, as written in the request. The token
	// stops working when it is no longer the user's.
	Email string
	// TokenHash is the SHA-256 of the token, in hexadecimal.
	TokenHash string
	CreatedAt time.Time
	ExpiresAt time.Time
}

// ResetTokens keeps the password reset tokens, one for each user. Methods are safe for
// concurrent use.
//
// ResetPassword uses the store of DatabaseResetTokens in the transaction that changes the
// password. With any other store, one that wraps it included, a failure after Consume
// uses the token up without changing the password.
type ResetTokens interface {
	// Put stores rec in place of the token of rec.UserID.
	Put(ctx context.Context, rec ResetTokenRecord) error
	// Find returns the token of userID, or nil, nil. It may return an expired one.
	Find(ctx context.Context, userID string) (*ResetTokenRecord, error)
	// Delete removes the token of userID, if there is one.
	Delete(ctx context.Context, userID string) error
	// Consume removes the token of userID and reports true if it has the hash tokenHash and
	// expires after now. Otherwise it reports false and leaves a token that
	// did not expire: a wrong guess must not take away the user's link. The check and the
	// removal are one step, so that a token works once.
	Consume(ctx context.Context, userID, tokenHash string, now time.Time) (bool, error)
	// Prune deletes the tokens that expired by now and returns how many there were.
	Prune(ctx context.Context, now time.Time) (int64, error)
}

func (r *ResetTokenRecord) opens(tokenHash string, now time.Time) bool {
	return r != nil && r.ExpiresAt.After(now) && equal(r.TokenHash, tokenHash)
}

// CreatePasswordResetTokensTable creates the default table in a migration. For a custom
// PasswordResetConfig.Table use schema.Create(ctx, name, auth.PasswordResetTokensTable).
func CreatePasswordResetTokensTable(ctx context.Context) error {
	return schema.Create(ctx, defaultResetTable, PasswordResetTokensTable)
}

// DropPasswordResetTokensTable drops the default table in a migration.
func DropPasswordResetTokensTable(ctx context.Context) error {
	return schema.Drop(ctx, defaultResetTable)
}

// PasswordResetTokensTable defines the table of DatabaseResetTokens, for schema.Create in
// a migration.
func PasswordResetTokensTable(t *schema.Blueprint) {
	t.Text("user_id").Unique()
	t.Text("email")
	t.Text("token")
	t.Timestamp("created_at")
	t.Timestamp("expires_at")
	t.Index("expires_at")
}

func validateTable(table string) error {
	for part := range strings.SplitSeq(table, ".") {
		if !dbmeta.ValidIdent(part) || strings.Count(table, ".") > 1 {
			return errors.New("PasswordReset.Table must name a table, such as password_reset_tokens or auth.password_reset_tokens")
		}
	}
	return nil
}

// DatabaseResetTokens keeps the tokens in table of the app's database, PostgreSQL or
// SQLite, where the users are (password_reset_tokens when empty). Statements join the
// transaction of their ctx.
func DatabaseResetTokens(table string) ResetTokens {
	if table == "" {
		table = defaultResetTable
	}
	return databaseTokens(table)
}

type databaseTokens string

// transactional is a ResetTokens whose Consume can be undone with what follows it.
type transactional interface {
	transact(ctx context.Context, fn func(context.Context) error) error
}

func (databaseTokens) transact(ctx context.Context, fn func(context.Context) error) error {
	return db.Transaction(ctx, fn)
}

func (s databaseTokens) row(userID string) db.Builder {
	return db.Table(string(s)).Where(db.Eq("user_id", userID))
}

// putTries is how many times Put tries again when the row appears or goes away between its
// two statements. The row of another Put stays, so the next try updates it.
const putTries = 5

func (s databaseTokens) Put(ctx context.Context, rec ResetTokenRecord) error {
	values := db.Values{
		"email": rec.Email, "token": rec.TokenHash,
		"created_at": rec.CreatedAt.UTC(), "expires_at": rec.ExpiresAt.UTC(),
	}
	var err error
	for range putTries {
		err = db.Transaction(ctx, func(ctx context.Context) error {
			n, err := s.row(rec.UserID).Update(ctx, values)
			if err != nil || n > 0 {
				return err
			}
			row := maps.Clone(values)
			row["user_id"] = rec.UserID
			return db.Table(string(s)).Insert(ctx, row)
		})
		if !errors.Is(err, db.ErrConflict) {
			break
		}
	}
	return err
}

func (s databaseTokens) Find(ctx context.Context, userID string) (*ResetTokenRecord, error) {
	return firstToken(ctx, s.row(userID))
}

func firstToken(ctx context.Context, q db.Builder) (*ResetTokenRecord, error) {
	var row struct {
		UserID, Email, Token string
		CreatedAt, ExpiresAt time.Time
	}
	err := q.First(ctx, &row)
	return Found(&ResetTokenRecord{
		UserID: row.UserID, Email: row.Email, TokenHash: row.Token, CreatedAt: row.CreatedAt, ExpiresAt: row.ExpiresAt,
	}, err)
}

func (s databaseTokens) Delete(ctx context.Context, userID string) error {
	_, err := s.row(userID).Delete(ctx)
	return err
}

func (s databaseTokens) Consume(ctx context.Context, userID, tokenHash string, now time.Time) (consumed bool, err error) {
	err = db.Transaction(ctx, func(ctx context.Context) error {
		rec, err := firstToken(ctx, s.row(userID).ForUpdate())
		if err != nil || !rec.opens(tokenHash, now) {
			return err
		}
		consumed = true
		return s.Delete(ctx, userID)
	})
	return consumed && err == nil, err
}

func (s databaseTokens) Prune(ctx context.Context, now time.Time) (int64, error) {
	return db.Table(string(s)).Where(db.LTE("expires_at", now.UTC())).Delete(ctx)
}

// MemoryResetTokens keeps the tokens in the process, for tests and apps without a
// database: a restart loses them, and instances do not share them.
func MemoryResetTokens() ResetTokens {
	return &memoryTokens{records: map[string]ResetTokenRecord{}}
}

type memoryTokens struct {
	mu      sync.Mutex
	records map[string]ResetTokenRecord
}

func (m *memoryTokens) Put(_ context.Context, rec ResetTokenRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.records[rec.UserID] = rec
	return nil
}

func (m *memoryTokens) Find(_ context.Context, userID string) (*ResetTokenRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if rec, ok := m.records[userID]; ok {
		return &rec, nil
	}
	return nil, nil
}

func (m *memoryTokens) Delete(_ context.Context, userID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.records, userID)
	return nil
}

func (m *memoryTokens) Consume(_ context.Context, userID, tokenHash string, now time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if rec := m.records[userID]; !rec.opens(tokenHash, now) {
		return false, nil
	}
	delete(m.records, userID)
	return true, nil
}

func (m *memoryTokens) Prune(_ context.Context, now time.Time) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	before := len(m.records)
	for id, rec := range m.records {
		if !rec.ExpiresAt.After(now) {
			delete(m.records, id)
		}
	}
	return int64(before - len(m.records)), nil
}
