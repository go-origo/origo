package drive

import (
	"crypto/rand"
	"io"
	"mime"
	"net/http"
	"path"
	"strings"
)

const maxPathLen = 1024

// cleanPath validates and normalizes a relative slash-separated storage path.
// It rejects empty paths, leading/trailing slashes, backslashes, "." and ".."
// segments, empty segments, NUL bytes, ASCII control characters, and paths
// longer than 1024 bytes.
func cleanPath(p string) (string, error) {
	if p == "" || len(p) > maxPathLen {
		return "", fail(ErrInvalidPath, "", "path", "", "path must be between 1 and 1024 bytes", nil)
	}
	if strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") {
		return "", fail(ErrInvalidPath, "", "path", "", "path must not start or end with /", nil)
	}
	for i := range len(p) {
		c := p[i]
		if c < 0x20 || c == 0x7f || c == '\\' {
			return "", fail(ErrInvalidPath, "", "path", "", "path contains forbidden characters", nil)
		}
	}
	for seg := range strings.SplitSeq(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", fail(ErrInvalidPath, "", "path", "", "path contains invalid segment", nil)
		}
	}
	return p, nil
}

// cleanPrefix validates an optional directory prefix for List and DeleteDirectory.
// Empty string means the disk root; a trailing slash is trimmed after checking.
func cleanPrefix(p string) (string, error) {
	if p == "" || p == "/" {
		return "", nil
	}
	trimmed := strings.TrimSuffix(p, "/")
	if trimmed == "" {
		return "", nil
	}
	return cleanPath(trimmed)
}

// sanitizeExt extracts a safe lowercase file extension (letters and digits
// only, at most 16 bytes) from filename, or "" if none is valid.
func sanitizeExt(filename string) string {
	base := path.Base(strings.ReplaceAll(filename, `\`, "/"))
	ext := strings.ToLower(path.Ext(base))
	if ext == "" || len(ext) > 16 || ext[0] != '.' {
		return ""
	}
	for i := 1; i < len(ext); i++ {
		c := ext[i]
		isLetter := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if !isLetter && !isDigit {
			return ""
		}
	}
	return ext
}

// randomFilename returns a collision-free storage path in dir using the safe
// extension of originalName (if any).
func randomFilename(dir, originalName string) (string, error) {
	name := strings.ToLower(rand.Text()) + sanitizeExt(originalName)
	prefix, err := cleanPrefix(dir)
	if err != nil {
		return "", err
	}
	if prefix == "" {
		return name, nil
	}
	return cleanPath(prefix + "/" + name)
}

// detectMIME sniffs the media type from sample (up to 512 bytes). When sniffing
// returns text/plain it refines known text-based formats (such as CSV, JSON,
// XML, CSS, or SVG) using the path extension. Binary streams that fail
// magic-byte detection stay application/octet-stream so a spoofed filename
// extension cannot bypass WithAllowedTypes.
func detectMIME(p string, sample []byte) string {
	sniffed := http.DetectContentType(sample)
	mediaType, _, err := mime.ParseMediaType(sniffed)
	if err != nil {
		mediaType = "application/octet-stream"
	}
	if mediaType == "text/plain" && len(sample) > 0 {
		if ext := path.Ext(p); ext != "" {
			if byExt := mime.TypeByExtension(ext); byExt != "" {
				if mt, _, err := mime.ParseMediaType(byExt); err == nil && (strings.HasPrefix(mt, "text/") || mt == "application/json" || mt == "application/xml" || mt == "image/svg+xml") {
					return mt
				}
			}
		}
	}
	return mediaType
}

// guessMIMEByExt estimates a MIME type from the path extension alone. It is
// used only by LocalStore.List to avoid opening every file during directory walks.
func guessMIMEByExt(p string) string {
	if ext := path.Ext(p); ext != "" {
		if byExt := mime.TypeByExtension(ext); byExt != "" {
			if mt, _, err := mime.ParseMediaType(byExt); err == nil {
				return mt
			}
		}
	}
	return "application/octet-stream"
}

// readLimited reads r up to maxBytes, returning ErrFileTooLarge if more bytes
// remain. A non-positive maxBytes disables the limit.
func readLimited(r io.Reader, maxBytes int64, disk, op, p string) ([]byte, error) {
	if maxBytes <= 0 {
		data, err := io.ReadAll(r)
		if err != nil {
			return nil, fail(nil, disk, op, p, "read stream", err)
		}
		return data, nil
	}
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, fail(nil, disk, op, p, "read stream", err)
	}
	if int64(len(data)) > maxBytes {
		return nil, fail(ErrFileTooLarge, disk, op, p, "file exceeds maximum allowed bytes", nil)
	}
	return data, nil
}

func mimeAllowed(mediaType string, allowed []string) bool {
	if len(allowed) == 0 {
		return true
	}
	mt, _, err := mime.ParseMediaType(mediaType)
	if err != nil {
		mt = strings.ToLower(strings.TrimSpace(mediaType))
	}
	for _, want := range allowed {
		w := strings.ToLower(strings.TrimSpace(want))
		if w == "" {
			continue
		}
		if w == mt {
			return true
		}
		if prefix, ok := strings.CutSuffix(w, "/*"); ok && strings.HasPrefix(mt, prefix+"/") {
			return true
		}
	}
	return false
}
