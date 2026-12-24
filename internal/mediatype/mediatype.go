// Package mediatype reads the media type of a header that a client, or the
// part of a form a client sent, chose.
package mediatype

import (
	"errors"
	"mime"
)

// MaxBytes is the longest value Parse reads. A real one is a type and a
// boundary or a file name.
const MaxBytes = 8 << 10

// ErrTooLong is a value longer than MaxBytes.
var ErrTooLong = errors.New("the header is too long")

// Parse is mime.ParseMediaType for a value of at most MaxBytes: what that
// function keeps for a value with very many parameters is many times its
// length, and a part's header may be megabytes.
func Parse(v string) (mediatype string, params map[string]string, err error) {
	if len(v) > MaxBytes {
		return "", nil, ErrTooLong
	}
	return mime.ParseMediaType(v)
}
