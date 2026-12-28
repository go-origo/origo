package auth

import (
	"context"
	"errors"
	"reflect"

	db "github.com/go-origo/origo/database"
	"github.com/go-origo/origo/database/model"
	"github.com/go-origo/origo/internal/channel"
	"github.com/go-origo/origo/internal/dbmeta"
)

// ErrUserNotFound reports that nobody matches. Return it from a finder of Users or from a
// function of Via, such as to turn away a user the query did find.
var ErrUserNotFound = errors.New("auth: no user matches")

// Authenticatable is what the user model implements, on value receivers.
type Authenticatable interface {
	// AuthIdentifier returns the user's ID as text. Users.Find receives it back.
	AuthIdentifier() string
	// AuthPassword returns the hash of the password. Sessions and remember cookies stop
	// working when it changes.
	AuthPassword() string
	// AuthRememberToken returns the remember token, or "" if the user has none.
	AuthRememberToken() string
}

// Users finds and updates users. When nobody matches the finders return ErrUserNotFound,
// the db.ErrNotFound of a query as it is, or nil, nil; any other error fails the call. Find
// runs on every request of a logged-in user, so leaving a user out logs them out, and
// leaving them out of FindForLogin keeps them from logging in.
type Users[U Authenticatable] interface {
	Find(ctx context.Context, id string) (*U, error)
	FindForLogin(ctx context.Context, login string) (*U, error)
	// UpdatePassword stores hash if the user still has the password hash of user, and
	// otherwise changes nothing and reports false: another request changed the password
	// meanwhile, and must not be undone. Compare and write in one step.
	UpdatePassword(ctx context.Context, user *U, hash string) (bool, error)
	// UpdateRememberToken stores token if the user still has the remember token of user: a
	// logout that comes late must not undo what DisableTwoFactor stored.
	UpdateRememberToken(ctx context.Context, user *U, token string) error
}

// ModelUsers is the default Users: a model whose table has the columns id, password and
// remember_token, and the one users log in with. Embed it to change some methods:
//
//	type Users struct{ auth.ModelUsers[models.User] }
//
//	func (Users) Find(ctx context.Context, id string) (*models.User, error) {
//		user, err := model.Query[models.User]().Where(db.Eq("id", id), db.IsNull("suspended_at")).First(ctx)
//		return &user, err
//	}
type ModelUsers[U Authenticatable] struct {
	// Username is the column FindForLogin compares: "email" when empty.
	Username string
}

// Find implements Users.
func (ModelUsers[U]) Find(ctx context.Context, id string) (*U, error) {
	user, err := model.Query[U]().Where(db.Eq("id", id)).First(ctx)
	return Found(&user, err)
}

// FindForLogin implements Users.
func (m ModelUsers[U]) FindForLogin(ctx context.Context, login string) (*U, error) {
	column := m.Username
	if column == "" {
		column = "email"
	}
	user, err := model.Query[U]().Where(db.Eq(column, login)).First(ctx)
	return Found(&user, err)
}

// UpdatePassword implements Users.
func (ModelUsers[U]) UpdatePassword(ctx context.Context, user *U, hash string) (updated bool, err error) {
	// The hashes are compared here, since the column of a user without one may be NULL.
	err = db.Transaction(ctx, func(ctx context.Context) error {
		stored, err := model.Query[U]().Where(db.Eq("id", (*user).AuthIdentifier())).ForUpdate().First(ctx)
		if err != nil || stored.AuthPassword() != (*user).AuthPassword() {
			return err
		}
		updated = true
		return model.Update(ctx, &stored, db.Values{"password": hash})
	})
	return updated && err == nil, err
}

// UpdateRememberToken implements Users. It leaves updated_at alone: logging in and out
// does not edit the account.
//
// It goes through the table, since an update of the model sets updated_at.
func (ModelUsers[U]) UpdateRememberToken(ctx context.Context, user *U, token string) error {
	old := db.Eq("remember_token", (*user).AuthRememberToken())
	if (*user).AuthRememberToken() == "" {
		old = db.Or(old, db.IsNull("remember_token"))
	}
	_, err := userTable(user).Where(db.Eq("id", (*user).AuthIdentifier()), old).Update(ctx, db.Values{"remember_token": token})
	return err
}

func userTable[U any](user *U) db.Builder {
	table := dbmeta.TableName(reflect.TypeFor[U]().Name())
	if named, ok := any(*user).(interface{ TableName() string }); ok {
		table = named.TableName()
	}
	return db.Table(table)
}

// Found turns the result of a finder of Users or a function of Via into one form: nil, nil
// for ErrUserNotFound and db.ErrNotFound. The package applies it to every lookup, so call
// it only when you call a finder yourself.
func Found[U any](user *U, err error) (*U, error) {
	switch {
	case errors.Is(err, ErrUserNotFound), errors.Is(err, db.ErrNotFound):
		return nil, nil
	case err != nil:
		return nil, err
	}
	return user, nil
}

// FindUser returns the user that the Users of the app find by id, or nil, for a package of
// origo that keeps the IDs of users, such as origo/auth/passkeys.
func FindUser[U Authenticatable](_ channel.Key, ctx context.Context, id string) (*U, error) {
	users, err := usersOf[U](ctx)
	if err != nil {
		return nil, err
	}
	return Found(users.Find(ctx, id))
}
