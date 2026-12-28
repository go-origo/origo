package log

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	dailyPrefix = "origo-"
	dailySuffix = ".log"
)

// dailyFile writes to a file for each local day in dir, such as
// origo-2026-12-28.log, and removes the files from before the last days.
type dailyFile struct {
	dir  string
	days int

	mu   sync.Mutex
	day  string
	file *os.File
}

// start opens the day's file.
func (d *dailyFile) start() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.open(time.Now())
}

func (d *dailyFile) Write(p []byte) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	// Without the new day's file, such as on a full disk, yesterday's goes on.
	if err := d.open(time.Now()); err != nil && d.file == nil {
		return 0, err
	}
	return d.file.Write(p)
}

// open makes the file of now's day the current one, unless it already is.
func (d *dailyFile) open(now time.Time) error {
	day := now.Format(time.DateOnly)
	if d.file != nil && d.day == day {
		return nil
	}
	if err := os.MkdirAll(d.dir, 0o700); err != nil {
		return err
	}
	file, err := os.OpenFile(filepath.Join(d.dir, dailyPrefix+day+dailySuffix), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600) //nolint:gosec // G304: dir is operator configuration (LOG_DAILY_PATH)
	if err != nil {
		return err
	}
	if d.file != nil {
		_ = d.file.Close()
	}
	d.day, d.file = day, file
	d.prune(now)
	return nil
}

// prune leaves every other file of the directory alone. A failure is not
// reported: another process may have removed the file first.
func (d *dailyFile) prune(now time.Time) {
	if d.days == 0 {
		return
	}
	oldest := now.AddDate(0, 0, 1-d.days).Format(time.DateOnly)
	entries, _ := os.ReadDir(d.dir)
	for _, e := range entries {
		day, ok := strings.CutPrefix(e.Name(), dailyPrefix)
		day, isLog := strings.CutSuffix(day, dailySuffix)
		if !ok || !isLog || !e.Type().IsRegular() {
			continue
		}
		if _, err := time.Parse(time.DateOnly, day); err == nil && day < oldest {
			_ = os.Remove(filepath.Join(d.dir, e.Name()))
		}
	}
}

// Close closes the day's file. A later line opens it again.
func (d *dailyFile) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.file == nil {
		return nil
	}
	err := d.file.Close()
	d.file = nil
	return err
}
