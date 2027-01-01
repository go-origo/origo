package drive

import (
	"bytes"
	"context"
	"io"
	"slices"
	"strings"
	"sync"
	"time"
)

type memFile struct {
	data        []byte
	contentType string
	visibility  Visibility
	modTime     time.Time
}

// MemoryStore is a concurrency-safe in-memory Store used by the built-in
// "memory" driver and by drive/drivetest.
type MemoryStore struct {
	mu    sync.RWMutex
	files map[string]memFile
	now   func(context.Context) time.Time
}

// NewMemoryStore returns an empty in-memory Store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		files: map[string]memFile{},
		now:   clockOf(nil),
	}
}

func newMemoryStore(now func(context.Context) time.Time) *MemoryStore {
	return &MemoryStore{
		files: map[string]memFile{},
		now:   now,
	}
}

// Put implements Store.
func (m *MemoryStore) Put(ctx context.Context, p string, r io.Reader, opts PutOptions) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	data, err := readLimited(r, opts.MaxBytes, "", "put", p)
	if err != nil {
		return err
	}
	ct := opts.ContentType
	if ct == "" {
		ct = detectMIME(p, data[:min(len(data), 512)])
	}
	vis := opts.Visibility
	if vis == "" {
		vis = Private
	}
	m.mu.Lock()
	m.files[p] = memFile{
		data:        data,
		contentType: ct,
		visibility:  vis,
		modTime:     m.now(ctx).UTC(),
	}
	m.mu.Unlock()
	return nil
}

// Open implements Store.
func (m *MemoryStore) Open(ctx context.Context, p string) (io.ReadCloser, FileInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, FileInfo{}, err
	}
	m.mu.RLock()
	f, ok := m.files[p]
	if !ok {
		m.mu.RUnlock()
		return nil, FileInfo{}, fail(ErrNotFound, "", "open", p, "", nil)
	}
	info := FileInfo{
		Path:        p,
		Size:        int64(len(f.data)),
		ContentType: f.contentType,
		ModTime:     f.modTime,
		Visibility:  f.visibility,
	}
	m.mu.RUnlock()
	return memReader{bytes.NewReader(f.data)}, info, nil
}

// memReader reads the data of a file, which nothing changes: Put replaces it.
// It can seek, for range requests.
type memReader struct{ *bytes.Reader }

func (memReader) Close() error { return nil }

// Stat implements Store.
func (m *MemoryStore) Stat(ctx context.Context, p string) (FileInfo, error) {
	if err := ctx.Err(); err != nil {
		return FileInfo{}, err
	}
	m.mu.RLock()
	f, ok := m.files[p]
	if !ok {
		m.mu.RUnlock()
		return FileInfo{}, fail(ErrNotFound, "", "stat", p, "", nil)
	}
	info := FileInfo{
		Path:        p,
		Size:        int64(len(f.data)),
		ContentType: f.contentType,
		ModTime:     f.modTime,
		Visibility:  f.visibility,
	}
	m.mu.RUnlock()
	return info, nil
}

// Delete implements Store.
func (m *MemoryStore) Delete(ctx context.Context, p string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	delete(m.files, p)
	m.mu.Unlock()
	return nil
}

func (m *MemoryStore) move(ctx context.Context, from, to string, maxBytes int64) error {
	return m.relocate(ctx, "move", from, to, maxBytes, false)
}

func (m *MemoryStore) copy(ctx context.Context, from, to string, maxBytes int64) error {
	return m.relocate(ctx, "copy", from, to, maxBytes, true)
}

func (m *MemoryStore) relocate(ctx context.Context, op, from, to string, maxBytes int64, keep bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	f, ok := m.files[from]
	if !ok {
		return fail(ErrNotFound, "", op, from, "", nil)
	}
	if maxBytes > 0 && int64(len(f.data)) > maxBytes {
		return fail(ErrFileTooLarge, "", op, from, "file exceeds maximum allowed bytes", nil)
	}
	f.modTime = m.now(ctx).UTC()
	if !keep {
		delete(m.files, from)
	}
	m.files[to] = f
	return nil
}

// List implements Store.
func (m *MemoryStore) List(ctx context.Context, prefix string, recursive bool) ([]FileInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	matchPrefix := ""
	if prefix != "" {
		matchPrefix = prefix + "/"
	}
	m.mu.RLock()
	var out []FileInfo
	for p, f := range m.files {
		if matchPrefix != "" && !strings.HasPrefix(p, matchPrefix) {
			continue
		}
		if !recursive {
			rest := strings.TrimPrefix(p, matchPrefix)
			if strings.Contains(rest, "/") {
				continue
			}
		}
		out = append(out, FileInfo{
			Path:        p,
			Size:        int64(len(f.data)),
			ContentType: f.contentType,
			ModTime:     f.modTime,
			Visibility:  f.visibility,
		})
	}
	m.mu.RUnlock()
	slices.SortFunc(out, func(a, b FileInfo) int { return strings.Compare(a.Path, b.Path) })
	return out, nil
}

// SetVisibility implements Store.
func (m *MemoryStore) SetVisibility(ctx context.Context, p string, vis Visibility) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	f, ok := m.files[p]
	if !ok {
		return fail(ErrNotFound, "", "visibility", p, "", nil)
	}
	f.visibility = vis
	m.files[p] = f
	return nil
}

// Reset removes all files from m.
func (m *MemoryStore) Reset() {
	m.mu.Lock()
	clear(m.files)
	m.mu.Unlock()
}
