package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/go-origo/origo/internal/manifest"
)

// manifestFile is the name of the app's last manifest in its cache directory.
// Completion reads it to offer the app's own commands, so a Tab never builds nor
// runs the app; origo writes it whenever it reads the manifest anyway (check
// --app, client:ts, diff, event:list --dispatches) and after each build of origo dev.
const manifestFile = "manifest.json"

// refreshTimeout bounds the manifest:dump origo dev runs after a build.
const refreshTimeout = 30 * time.Second

// saveManifest keeps data, a manifest the app printed, for completion. It is a
// convenience: data that is no manifest, or an error, leaves the previous one.
func saveManifest(dir, pkg string, e env, data []byte) {
	if e.cacheDir == nil {
		return
	}
	if _, err := manifest.Decode(bytes.NewReader(data)); err != nil {
		return
	}
	cache, err := e.cacheDir(dir, pkg)
	if err != nil || os.MkdirAll(cache, 0o700) != nil {
		return
	}
	tmp, err := os.CreateTemp(cache, manifestFile+".*")
	if err != nil {
		return
	}
	_, werr := tmp.Write(data)
	cerr := tmp.Close()
	if werr != nil || cerr != nil || os.Rename(tmp.Name(), filepath.Join(cache, manifestFile)) != nil {
		_ = os.Remove(tmp.Name())
	}
}

// loadManifest returns the last manifest saved for the app, or nil.
func loadManifest(dir, pkg string, e env) *manifest.Manifest {
	if e.cacheDir == nil {
		return nil
	}
	cache, err := e.cacheDir(dir, pkg)
	if err != nil {
		return nil
	}
	data, err := os.ReadFile(filepath.Join(cache, manifestFile)) //nolint:gosec // G304: origo's own cache file
	if err != nil {
		return nil
	}
	m, err := manifest.Decode(bytes.NewReader(data))
	if err != nil {
		return nil
	}
	return m
}

// refreshManifest runs the app's manifest:dump with bin, saves its output and
// returns it. The app creates itself as it does to serve, its modules started, and
// prints nothing to the terminal.
func refreshManifest(ctx context.Context, dir, pkg, bin string, e env) (*manifest.Manifest, error) {
	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	var out, errOut bytes.Buffer
	cmd := exec.CommandContext(ctx, bin, "manifest:dump") //nolint:gosec // G204: runs the app binary origo just built, as go run does
	cmd.Dir = dir
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("manifest:dump: %w\n%s", err, bytes.TrimSpace(errOut.Bytes()))
	}
	saveManifest(dir, pkg, e, out.Bytes())
	return manifest.Decode(&out)
}
