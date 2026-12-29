package image_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/image"
	"github.com/go-origo/origo/image/imagetest"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
)

// files stands for origo/drive, which this module does not require.
type files struct{ sync.Map }

func (f *files) Put(_ context.Context, path string, data []byte) error {
	f.Store(path, data)
	return nil
}

var drive files

type AvatarInput struct {
	User   int64  `json:"user" http:"path=user"`
	Avatar []byte `json:"avatar"` // base64 in JSON
}

func SetAvatar(ctx context.Context, in AvatarInput) (core.NoOutput, core.Err[image.Invalid]) {
	data, err := image.From(bytes.NewReader(in.Avatar)).Orient().Cover(256, 256).ToJPEG().Bytes(ctx)
	if err != nil {
		return core.NoOutput{}, err
	}
	err = drive.Put(ctx, fmt.Sprintf("avatars/%d.jpg", in.User), data)
	return core.NoOutput{}, err
}

func TestSetAvatar(t *testing.T) {
	c := origotest.New(t, origo.Options[core.App]{
		Config:   origo.Config{Channels: []core.Channel{web.New(web.Config{})}},
		Env:      origo.NewEnv(nil),
		Register: func(app *core.App) { app.HTTP("PUT /users/{user}/avatar").Command(SetAvatar) },
	})
	upload := func(data []byte) *origotest.Result {
		return c.HTTP("PUT /users/7/avatar", origotest.JSON(map[string]any{"avatar": data}))
	}
	upload(imagetest.PNG(1200, 800)).OK()
	stored, ok := drive.Load("avatars/7.jpg")
	if !ok {
		t.Fatal("nothing was stored")
	}
	imagetest.AssertSize(t, stored.([]byte), 256, 256)

	upload([]byte("no image")).Status(http.StatusBadRequest).Code("invalid_image").Category(core.CategoryInvalid)
}
