package store

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	maxNameLength = 1024
	maxTypeLength = 255
)

// Errors about what the caller asked to store.
var (
	ErrInvalidName = errors.New("invalid name")
	ErrInvalidType = errors.New("invalid content type")
)

// ValidateName returns an error that wraps ErrInvalidName if no object can have
// this name. Names are compared byte by byte: two ways to encode the same
// character in Unicode make two names.
func ValidateName(name string) error {
	switch {
	case name == "":
		return fmt.Errorf("%w: it is empty", ErrInvalidName)
	case len(name) > maxNameLength:
		return fmt.Errorf("%w: it is longer than %d bytes", ErrInvalidName, maxNameLength)
	case !utf8.ValidString(name):
		return fmt.Errorf("%w: it is not UTF-8", ErrInvalidName)
	case strings.ContainsFunc(name, unicode.IsControl):
		return fmt.Errorf("%w: it contains a control character", ErrInvalidName)
	}
	for segment := range strings.SplitSeq(name, "/") {
		switch segment {
		case "":
			return fmt.Errorf("%w: it starts or ends with a slash or has two in a row", ErrInvalidName)
		case ".", "..":
			return fmt.Errorf("%w: %q cannot stand between slashes", ErrInvalidName, segment)
		}
	}
	return nil
}

// validateType accepts what can be sent back in a Content-Type header.
func validateType(contentType string) error {
	if len(contentType) > maxTypeLength {
		return fmt.Errorf("%w: it is longer than %d bytes", ErrInvalidType, maxTypeLength)
	}
	if strings.ContainsFunc(contentType, func(r rune) bool { return r < ' ' || r > '~' }) {
		return fmt.Errorf("%w: it is not printable ASCII", ErrInvalidType)
	}
	return nil
}
