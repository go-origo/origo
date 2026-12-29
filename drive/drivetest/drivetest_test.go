package drivetest_test

import (
	"bytes"
	"context"
	"sync"
	"testing"

	"github.com/go-origo/origo"
	"github.com/go-origo/origo/core"
	"github.com/go-origo/origo/drive"
	"github.com/go-origo/origo/drive/drivetest"
	origotest "github.com/go-origo/origo/testing"
	"github.com/go-origo/origo/web"
)

func TestFake(t *testing.T) {
	f := drivetest.New()
	t.Run("contract", func(t *testing.T) { drivetest.Run(t, f) })
	if err := f.Put(t.Context(), "a", bytes.NewBufferString("hello"), drive.PutOptions{Visibility: drive.Public}); err != nil {
		t.Fatal(err)
	}
	drivetest.AssertExists(t, f, "a")
	drivetest.AssertMissing(t, f, "missing")
	drivetest.AssertContent(t, f, "a", []byte("hello"))
	drivetest.AssertVisibility(t, f, "a", drive.Public)
	drivetest.AssertCount(t, f, 1)
	d := f.Disk("public")
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if f.Disk("public") != d {
				t.Error("different disk")
			}
		})
	}
	wg.Wait()
	if err := d.Put(t.Context(), "b", bytes.NewReader(nil), drive.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	f.Reset()
	drivetest.AssertCount(t, f, 0)
	drivetest.AssertCount(t, d, 0)
}

type noVisibility struct{ drive.Store }

func (noVisibility) SetVisibility(context.Context, string, drive.Visibility) error {
	return drive.ErrUnsupported
}

func TestRunWithoutVisibility(t *testing.T) {
	drivetest.Run(t, noVisibility{drivetest.New()})
}

func TestIsolateHTTP(t *testing.T) {
	original := map[string]drive.DiskConfig{"public": {Visibility: drive.Public}}
	opts, fake := drivetest.Isolate(origo.Options[core.App]{
		Env: origo.NewEnv(nil), Config: origo.Config{Channels: []core.Channel{web.New(web.Config{})}},
		Configure: func(cfg *origo.Config, _ *origo.Env) { origo.Section[drive.Config](cfg).Disks = original },
		Register: func(a *core.App) {
			a.HTTP("POST /write").Command(func(ctx context.Context, _ core.NoInput) (core.NoOutput, core.NoErrors) {
				if err := drive.Put(ctx, "a", []byte("default")); err != nil {
					t.Error(err)
				}
				if err := drive.Disk("public").Put(ctx, "b", []byte("named")); err != nil {
					t.Error(err)
				}
				return core.NoOutput{}, nil
			})
		},
	})
	origotest.New(t, opts).HTTP("POST /write").OK()
	drivetest.AssertContent(t, fake, "a", []byte("default"))
	drivetest.AssertContent(t, fake.Disk("public"), "b", []byte("named"))
	if original["public"].Store != nil {
		t.Fatal("original map mutated")
	}
}
