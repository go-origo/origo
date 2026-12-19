package session

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// sweepEvery is how often Create also drops what expired.
const sweepEvery = time.Minute

// memoryStore is the Memory driver.
//
// ponytail: unbounded, and a sweep reads every session; meant for development and
// tests, as deploy:check says.
type memoryStore struct {
	mu      sync.Mutex
	records map[string]Record
	swept   time.Time
}

func (m *memoryStore) Read(_ context.Context, id string) ([]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.records[id]
	return rec.Payload, ok, nil
}

func (m *memoryStore) Create(_ context.Context, id string, rec Record) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if now := rec.LastActivity; now.Sub(m.swept) >= sweepEvery {
		m.swept = now
		for id, r := range m.records {
			if !now.Before(r.ExpiresAt) {
				delete(m.records, id)
			}
		}
	}
	m.records[id] = rec
	return nil
}

func (m *memoryStore) Update(_ context.Context, id string, rec Record) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.records[id]; !ok {
		return false, nil
	}
	m.records[id] = rec
	return true, nil
}

func (m *memoryStore) Delete(_ context.Context, id string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.records[id]
	delete(m.records, id)
	return ok, nil
}

// fileStore is the File driver: a file per session, replaced atomically, whose
// modification time is the expiry.
//
// ponytail: mu makes Update one step in this process only; processes that share the
// directory can still bring back a session another one just deleted. Several
// instances should use the database or Redis driver.
type fileStore struct {
	dir   string
	mu    sync.Mutex
	swept time.Time
}

// filePrefix marks the files of the driver: a sweep touches no others.
const filePrefix = "origo_session_"

func (f *fileStore) path(id string) string { return filepath.Join(f.dir, filePrefix+id) }

func (f *fileStore) Read(_ context.Context, id string) ([]byte, bool, error) {
	b, err := os.ReadFile(f.path(id)) //nolint:gosec // G703: id is the hexadecimal hash of the cookie
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	return b, err == nil, err
}

func (f *fileStore) Create(_ context.Context, id string, rec Record) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := os.MkdirAll(f.dir, 0o700); err != nil {
		return err
	}
	if now := rec.LastActivity; now.Sub(f.swept) >= sweepEvery {
		f.swept = now
		f.sweep(now)
	}
	return f.write(id, rec)
}

func (f *fileStore) Update(_ context.Context, id string, rec Record) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := os.Stat(f.path(id)); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	err := f.write(id, rec)
	return err == nil, err
}

func (f *fileStore) Delete(_ context.Context, id string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	err := os.Remove(f.path(id))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func (f *fileStore) write(id string, rec Record) error {
	tmp, err := os.CreateTemp(f.dir, filePrefix+"tmp") // mode 0600
	if err != nil {
		return err
	}
	_, err = tmp.Write(rec.Payload)
	err = errors.Join(err, tmp.Close())
	if err == nil {
		err = os.Chtimes(tmp.Name(), rec.ExpiresAt, rec.ExpiresAt)
	}
	if err == nil {
		err = os.Rename(tmp.Name(), f.path(id))
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
	return err
}

// sweep removes expired files. It waits an hour longer, so that it never takes the
// temporary file another process is writing. What it can't remove it leaves.
func (f *fileStore) sweep(now time.Time) {
	entries, _ := os.ReadDir(f.dir)
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), filePrefix) {
			continue
		}
		if info, err := e.Info(); err == nil && now.Sub(info.ModTime()) > time.Hour {
			_ = os.Remove(filepath.Join(f.dir, e.Name()))
		}
	}
}
