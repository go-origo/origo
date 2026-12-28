// Package disposition formats the Content-Disposition header of a file, the same
// for every driver of origo/drive.
package disposition

import (
	"fmt"
	"path"
	"strings"
)

// Format returns the header value for kind, "inline" or "attachment", and the last
// element of name, or of file when name has none. It has an ASCII filename and, when
// that differs from the name, the exact one in filename* (RFC 6266).
func Format(kind, name, file string) string {
	if name = path.Base(strings.ReplaceAll(name, `\`, "/")); name == "." || name == ".." || name == "/" {
		name = path.Base(file)
	}
	ascii := strings.Map(func(r rune) rune {
		switch {
		case r == '%':
			return -1
		case r < ' ' || r >= 0x7f || r == '"' || r == '\\':
			return '_'
		}
		return r
	}, name)
	value := kind + `; filename="` + ascii + `"`
	if ascii == name {
		return value
	}
	var exact strings.Builder
	for _, b := range []byte(name) {
		if '0' <= b && b <= '9' || 'a' <= b && b <= 'z' || 'A' <= b && b <= 'Z' || strings.IndexByte("!#$&+-.^_`|~", b) >= 0 {
			_ = exact.WriteByte(b)
		} else {
			_, _ = fmt.Fprintf(&exact, "%%%02X", b)
		}
	}
	return value + "; filename*=UTF-8''" + exact.String()
}
