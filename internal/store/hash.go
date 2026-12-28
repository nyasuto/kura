package store

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
)

// Hash is the SHA-256 of a content.
type Hash [sha256.Size]byte

// ParseHash reads the form that String returns, and no other one.
func ParseHash(text string) (Hash, error) {
	var hash Hash
	if len(text) != hex.EncodedLen(len(hash)) {
		return Hash{}, fmt.Errorf("not a SHA-256 in hexadecimal: %q", text)
	}
	if _, err := hex.Decode(hash[:], []byte(text)); err != nil || hash.String() != text {
		return Hash{}, fmt.Errorf("not a SHA-256 in lower-case hexadecimal: %q", text)
	}
	return hash, nil
}

// String returns the hash in lower-case hexadecimal.
func (h Hash) String() string { return hex.EncodeToString(h[:]) }

// MarshalText implements encoding.TextMarshaler.
func (h Hash) MarshalText() ([]byte, error) { return []byte(h.String()), nil }

// UnmarshalText implements encoding.TextUnmarshaler.
func (h *Hash) UnmarshalText(text []byte) (err error) {
	*h, err = ParseHash(string(text))
	return err
}
