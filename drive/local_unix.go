//go:build unix

package drive

import (
	"io/fs"
	"syscall"
)

// singleLink reports whether the file of fi is known to have no other hard
// link. An unknown link count is false.
func singleLink(fi fs.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && st.Nlink == 1
}
