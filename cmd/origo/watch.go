package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/fsnotify/fsnotify"
)

// defaultExts are the extensions dev watches besides go.mod, go.sum and .env
// files: Go and the files an app usually embeds.
var defaultExts = []string{".go", ".html", ".gohtml", ".tmpl", ".css", ".js", ".sql", ".json", ".yaml", ".yml", ".toml"}

// skippedDirs are never walked, wherever they are.
var skippedDirs = []string{"node_modules", "testdata", "vendor"}

// watchSet is what dev watches: files by extension, under every directory but
// the excluded ones.
type watchSet struct {
	exts  map[string]bool
	names map[string]bool // excluded directory names, anywhere
	paths map[string]bool // excluded directories, slash-separated from the root
}

// newWatchSet adds extensions (with or without the dot) to the defaults, and
// excludes directories: a name such as tmp anywhere, a path such as web/dist
// from the module root.
func newWatchSet(exts, exclude []string) (watchSet, error) {
	w := watchSet{exts: map[string]bool{}, names: map[string]bool{}, paths: map[string]bool{}}
	for _, ext := range defaultExts {
		w.exts[ext] = true
	}
	for _, name := range skippedDirs {
		w.names[name] = true
	}
	for _, ext := range exts {
		ext = "." + strings.ToLower(strings.TrimPrefix(ext, "."))
		if ext == "." || strings.ContainsAny(ext[1:], `./\*?`) {
			return watchSet{}, fmt.Errorf("--watch-ext %q: want an extension, such as svg", ext[1:])
		}
		w.exts[ext] = true
	}
	for _, dir := range exclude {
		dir = strings.TrimSuffix(filepath.ToSlash(dir), "/")
		if dir == "" || dir == "." || path.IsAbs(dir) || path.Clean(dir) != dir || dir == ".." || strings.HasPrefix(dir, "../") {
			return watchSet{}, fmt.Errorf("--exclude %q: want a directory inside the module, such as tmp or web/dist", dir)
		}
		if strings.Contains(dir, "/") {
			w.paths[dir] = true
		} else {
			w.names[dir] = true
		}
	}
	return w, nil
}

// watched reports whether a change to the file restarts the app.
func (w watchSet) watched(name string) bool {
	if name == "go.mod" || name == "go.sum" || name == ".env" || strings.HasPrefix(name, ".env.") {
		return true
	}
	return w.exts[strings.ToLower(filepath.Ext(name))]
}

// skipped reports whether dev walks past the directory rel, relative to the root.
func (w watchSet) skipped(rel, name string) bool {
	return strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || w.names[name] || w.paths[rel]
}

// scan fingerprints the watched files under root by path, size and
// modification time.
func (w watchSet) scan(root string) (string, error) {
	h := sha256.New()
	err := filepath.WalkDir(root, func(p string, entry fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) { // removed while walking
				return nil
			}
			return err
		}
		name := entry.Name()
		if entry.IsDir() {
			if p != root {
				rel, _ := filepath.Rel(root, p)
				if w.skipped(filepath.ToSlash(rel), name) {
					return filepath.SkipDir
				}
			}
			return nil
		}
		if !entry.Type().IsRegular() || !w.watched(name) {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		_, _ = fmt.Fprintf(h, "%s\x00%d\x00%d\n", p, info.Size(), info.ModTime().UnixNano())
		return nil
	})
	return hex.EncodeToString(h.Sum(nil)), err
}

// notify sends on changed when the system reports a change to a watched file
// under root, or to a directory: each directory is watched on its own, and a
// new one is added as it appears.
func (w watchSet) notify(ctx context.Context, root string, changed chan<- struct{}) error {
	fw, err := fsnotify.NewWatcher()
	if err != nil {
		return fmt.Errorf("%w (try --poll)", err)
	}
	defer func() { _ = fw.Close() }()
	if err := w.addTree(fw, root, root); err != nil {
		return fmt.Errorf("%w (try --poll)", err)
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case ev, ok := <-fw.Events:
			if !ok {
				return nil
			}
			if w.relevant(fw, root, ev) {
				markChanged(changed)
			}
		case err, ok := <-fw.Errors:
			if !ok {
				return nil
			}
			if !errors.Is(err, fsnotify.ErrEventOverflow) {
				return err
			}
			// Events were lost: something changed, but not known what.
			markChanged(changed)
		}
	}
}

// relevant reports whether ev changes what the app is built from, adding the
// directories it creates to fw.
func (w watchSet) relevant(fw *fsnotify.Watcher, root string, ev fsnotify.Event) bool {
	name := filepath.Base(ev.Name)
	rel, err := filepath.Rel(root, ev.Name)
	if err != nil {
		return false
	}
	rel = filepath.ToSlash(rel)
	if ev.Has(fsnotify.Create) {
		if info, err := os.Lstat(ev.Name); err == nil && info.IsDir() {
			if w.skipped(rel, name) {
				return false
			}
			// Files may already be in it: they count as a change.
			_ = w.addTree(fw, root, ev.Name)
			return true
		}
	}
	switch {
	case ev.Op == fsnotify.Chmod: // attributes only, such as an editor's touch
		return false
	case w.watched(name):
		return true
	case ev.Has(fsnotify.Remove) || ev.Has(fsnotify.Rename):
		// A directory that goes away may hold watched files; it has no extension.
		return filepath.Ext(name) == "" && !w.skipped(rel, name)
	}
	return false
}

// addTree watches dir and every directory under it that is not skipped.
func (w watchSet) addTree(fw *fsnotify.Watcher, root, dir string) error {
	return filepath.WalkDir(dir, func(p string, entry fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if !entry.IsDir() {
			return nil
		}
		if p != root {
			rel, _ := filepath.Rel(root, p)
			if w.skipped(filepath.ToSlash(rel), entry.Name()) {
				return filepath.SkipDir
			}
		}
		return fw.Add(p)
	})
}

// poll scans root every interval and sends on changed when the fingerprint of
// the watched files differs from the last one.
func (w watchSet) poll(interval time.Duration) func(ctx context.Context, root string, changed chan<- struct{}) error {
	return func(ctx context.Context, root string, changed chan<- struct{}) error {
		seen, err := w.scan(root)
		if err != nil {
			return err
		}
		tick := time.NewTicker(interval)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return nil
			case <-tick.C:
				now, err := w.scan(root)
				if err != nil {
					return err
				}
				if now != seen {
					seen = now
					markChanged(changed)
				}
			}
		}
	}
}

// markChanged records a change without blocking: one pending change is enough.
func markChanged(changed chan<- struct{}) {
	select {
	case changed <- struct{}{}:
	default:
	}
}
