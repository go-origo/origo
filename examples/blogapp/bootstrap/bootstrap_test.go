package bootstrap_test

import (
	"context"
	"os"
	"testing"

	"github.com/go-origo/origo"

	"github.com/go-origo/origo/examples/blogapp/bootstrap"
)

// TestOptionsBuild builds the whole app without a database: the bindings,
// the model list and the migrate commands must pass Build even while the
// database stays off, so this runs without DATABASE_URL.
func TestOptionsBuild(t *testing.T) {
	// An empty DATABASE_URL fails closed: unset it, restoring it afterwards.
	t.Setenv("DATABASE_URL", "")
	if err := os.Unsetenv("DATABASE_URL"); err != nil {
		t.Fatal(err)
	}
	a, err := origo.New(bootstrap.Options())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close(context.WithoutCancel(t.Context())) })
}
