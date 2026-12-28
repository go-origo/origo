package feature_test

import (
	"context"
	"hash/crc32"
	"strconv"

	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/feature"
)

// A rollout to half of the users. The hash of the name and the ID makes each feature choose
// its own half; the stored answer keeps a user in it when the percentage changes.
func ExampleDefine_rollout() {
	newSearch := feature.Define("new-search", func(_ context.Context, u *Account) (bool, error) {
		return crc32.ChecksumIEEE([]byte("new-search|"+strconv.FormatInt(u.ID, 10)))%100 < 50, nil
	})
	_ = newSearch // a package-level variable in an app
}

// The answers of the logged-in user, for a frontend. The features are for *Account, so the
// value that requires a login is passed as &in.User.
func ExampleAll() {
	type flagsInput struct {
		User Account `ext:"auth"`
	}
	flags := func(ctx context.Context, in flagsInput) (map[string]any, core.NoErrors) {
		all, err := feature.All(ctx, &in.User)
		return all, err // {"new-search": true, "button-color": "green"}
	}
	_ = flags // a.HTTP("GET /features").Command(Flags)
}

type Account struct{ ID int64 }
