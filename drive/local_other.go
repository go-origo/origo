//go:build !unix

package drive

import "io/fs"

// hasMultipleLinks reports whether fi refers to an inode with more than one
// directory entry. On non-Unix platforms it conservatively returns false.
func hasMultipleLinks(fs.FileInfo) bool {
	return false
}
