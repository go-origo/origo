package drive

import (
	"errors"
	"fmt"
	"io/fs"
)

var (
	// ErrNotFound is returned when a file does not exist. Errors with this kind
	// also match fs.ErrNotExist via errors.Is.
	ErrNotFound = errors.New("drive: file not found")
	// ErrInvalidPath is returned when a storage path is empty, absolute,
	// contains traversal segments ("..", "."), backslashes, or control chars.
	ErrInvalidPath = errors.New("drive: invalid path")
	// ErrUnknownDisk is returned when Disk names a disk not in Config.Disks.
	ErrUnknownDisk = errors.New("drive: unknown disk")
	// ErrFileTooLarge is returned when a write or upload exceeds the configured cap.
	ErrFileTooLarge = errors.New("drive: file exceeds maximum size")
	// ErrDisallowedType is returned when an upload's sniffed MIME type is not allowed.
	ErrDisallowedType = errors.New("drive: file content type is not allowed")
	// ErrNoSigningKey is returned when signing or verifying a local URL without Config.SigningKey.
	ErrNoSigningKey = errors.New("drive: DRIVE_SIGNING_KEY is not set")
	// ErrInvalidSignature is returned when a signed URL fails HMAC verification.
	ErrInvalidSignature = errors.New("drive: invalid URL signature")
	// ErrExpiredURL is returned when a signed URL's expiration time has passed.
	ErrExpiredURL = errors.New("drive: signed URL has expired")
	// ErrUnsupported is returned when a disk or operation cannot perform the request
	// (such as URL on a private file or a disk without BaseURL).
	ErrUnsupported = errors.New("drive: operation not supported")
)

// Error wraps a drive failure with its category without quoting secrets, keys,
// or raw driver URLs.
type Error struct {
	Kind   error
	Disk   string
	Op     string
	Path   string
	Detail string
	Err    error
}

// Error returns a sanitized description of the failure.
func (e *Error) Error() string {
	var b string
	switch {
	case e.Disk != "" && e.Op != "":
		b = fmt.Sprintf("drive (%s) %s", e.Disk, e.Op)
	case e.Disk != "":
		b = fmt.Sprintf("drive (%s)", e.Disk)
	case e.Op != "":
		b = fmt.Sprintf("drive %s", e.Op)
	default:
		b = "drive"
	}
	if e.Path != "" {
		b += " " + e.Path
	}
	switch {
	case e.Detail != "":
		return b + ": " + e.Detail
	case e.Kind != nil:
		return b + ": " + e.Kind.Error()
	case e.Err != nil:
		return b + ": " + e.Err.Error()
	default:
		return b
	}
}

// Unwrap lets errors.Is match Kind, fs.ErrNotExist (when Kind is ErrNotFound),
// and the underlying cause.
func (e *Error) Unwrap() []error {
	var out []error
	if e.Kind != nil {
		out = append(out, e.Kind)
		if errors.Is(e.Kind, ErrNotFound) {
			out = append(out, fs.ErrNotExist)
		}
	}
	if e.Err != nil {
		out = append(out, e.Err)
	}
	return out
}

func fail(kind error, disk, op, path, detail string, err error) error {
	return &Error{Kind: kind, Disk: disk, Op: op, Path: path, Detail: detail, Err: err}
}
