//go:build unix

package drive

import (
	"io/fs"
	"syscall"
)

// hasMultipleLinks reports whether fi refers to an inode with more than one
// directory entry (hard link).
func hasMultipleLinks(fi fs.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && st.Nlink > 1
}
