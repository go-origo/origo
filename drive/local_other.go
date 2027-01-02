//go:build !unix

package drive

import "io/fs"

// singleLink reports whether the file of fi is known to have no other hard
// link. Here the link count is unknown, since fs.FileInfo does not have it.
func singleLink(fs.FileInfo) bool {
	return false
}
