package passkeys

import (
	"context"
	"encoding/base64"
	"errors"
	"time"

	"github.com/go-webauthn/webauthn/protocol"

	"github.com/go-origo/origo/auth"
	"github.com/go-origo/origo/core"
	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/schema"
	"github.com/go-origo/origo/internal/channel"
)

// Passkey is a passkey of a user, without its key.
type Passkey struct {
	ID         int64      `json:"id"`
	Name       string     `json:"name"`
	LastUsedAt *time.Time `json:"last_used_at"`
	CreatedAt  time.Time  `json:"created_at"`
}

// CreateTable creates the table passkeys, as a migration. Its rows go with their user, a row
// of users with an integer ID. For another table or type of ID, write the migration yourself
// with the same columns and a user_id that fits.
func CreateTable(ctx context.Context) error {
	return schema.Create(ctx, "passkeys", func(t *schema.Blueprint) {
		t.ID()
		t.ForeignID("user_id").Constrained().CascadeOnDelete()
		t.String("name")
		t.Text("credential_id").Unique()
		t.JSON("credential")
		t.Timestamp("last_used_at").Nullable()
		t.Timestamps()
		t.Index("user_id")
	})
}

// List returns the passkeys of user, oldest first.
func List[U auth.Authenticatable](ctx context.Context, user *U) ([]Passkey, error) {
	passkeys := []Passkey{}
	err := db.Table("passkeys").Select("id", "name", "last_used_at", "created_at").
		Where(db.Eq("user_id", (*user).AuthIdentifier())).OrderBy("id").Get(ctx, &passkeys)
	for i := range passkeys {
		passkeys[i] = passkeys[i].utc()
	}
	return passkeys, err
}

// Delete removes the passkey id of user. It refuses one of another user with 403 and a
// missing one with 404, as an *auth.Denial. It dispatches Deleted.
func Delete[U auth.Authenticatable](ctx context.Context, user *U, id int64) error {
	var r row
	err := db.Table("passkeys").Select("id", "user_id", "name", "last_used_at", "created_at").Where(db.Eq("id", id)).First(ctx, &r)
	if errors.Is(err, db.ErrNotFound) {
		return auth.DenyAsNotFound()
	} else if err != nil {
		return err
	}
	if err := auth.Allow(r.UserID == (*user).AuthIdentifier()); err != nil {
		return err
	}
	if n, err := db.Table("passkeys").Where(db.Eq("id", id)).Delete(ctx); err != nil {
		return err
	} else if n == 0 {
		return auth.DenyAsNotFound()
	}
	dispatch(ctx, Deleted[U]{User: *user, Passkey: r.passkey()})
	return nil
}

// record is the column credential.
type record struct {
	PublicKey  []byte `json:"public_key"` // COSE
	SignCount  uint32 `json:"sign_count"`
	UserHandle string `json:"user_handle"`
	AAGUID     []byte `json:"aaguid"` // the model of the device, if it tells
}

type row struct {
	ID         int64
	UserID     string
	Name       string
	Credential record `db:"credential,json"`
	LastUsedAt *time.Time
	CreatedAt  time.Time
}

func (r row) passkey() Passkey {
	return Passkey{ID: r.ID, Name: r.Name, LastUsedAt: r.LastUsedAt, CreatedAt: r.CreatedAt}.utc()
}

func (p Passkey) utc() Passkey {
	p.CreatedAt = p.CreatedAt.UTC()
	if p.LastUsedAt != nil {
		p.LastUsedAt = new(p.LastUsedAt.UTC())
	}
	return p
}

func credentialID(id []byte) string { return base64.RawURLEncoding.EncodeToString(id) }

func insert(ctx context.Context, userID, name string, id []byte, r record) (Passkey, error) {
	raw, err := channel.MarshalJSON(r)
	if err != nil {
		return Passkey{}, err
	}
	p := Passkey{Name: name, CreatedAt: core.Now(ctx).UTC()}
	var inserted struct{ ID int64 }
	err = db.SelectOne(ctx, &inserted, `INSERT INTO passkeys (user_id, name, credential_id, credential, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $5) RETURNING id`, userID, name, credentialID(id), string(raw), p.CreatedAt)
	p.ID = inserted.ID
	return p, err
}

// lock reads the passkey with the credential id for an update, of the user with userID
// unless that is "".
func lock(ctx context.Context, id []byte, userID string) (row, error) {
	q := db.Table("passkeys").Where(db.Eq("credential_id", credentialID(id)))
	if userID != "" {
		q = q.Where(db.Eq("user_id", userID))
	}
	var r row
	err := q.Select("id", "user_id", "name", "credential", "last_used_at", "created_at").ForUpdate().First(ctx, &r)
	return r, err
}

// used stores the credential after a use.
func (r row) used(ctx context.Context) (Passkey, error) {
	raw, err := channel.MarshalJSON(r.Credential)
	if err != nil {
		return Passkey{}, err
	}
	now := core.Now(ctx).UTC()
	_, err = db.Table("passkeys").Where(db.Eq("id", r.ID)).
		Update(ctx, db.Values{"credential": string(raw), "last_used_at": now, "updated_at": now})
	r.LastUsedAt = &now
	return r.passkey(), err
}

// descriptors returns the credentials of a user, for the browser.
func descriptors(ctx context.Context, userID string) ([]protocol.CredentialDescriptor, error) {
	ids, err := db.Pluck[string](ctx, db.Table("passkeys").Where(db.Eq("user_id", userID)).OrderBy("id"), "credential_id")
	if err != nil {
		return nil, err
	}
	list := make([]protocol.CredentialDescriptor, len(ids))
	for i, id := range ids {
		raw, err := base64.RawURLEncoding.DecodeString(id)
		if err != nil {
			return nil, err
		}
		list[i] = protocol.CredentialDescriptor{Type: protocol.PublicKeyCredentialType, CredentialID: raw}
	}
	return list, nil
}
