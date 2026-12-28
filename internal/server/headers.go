package server

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"strings"

	"github.com/nyasuto/kura/internal/store"
)

// requestError refuses a request because of its headers.
type requestError struct {
	status  int
	message string
}

func (e *requestError) Error() string { return e.message }

func badRequestf(format string, args ...any) error {
	return &requestError{http.StatusBadRequest, fmt.Sprintf(format, args...)}
}

// parsePut reads the headers of a PUT request. It refuses those that would be
// wrong to ignore, because the client relies on them.
func parsePut(r *http.Request, name string) (store.PutRequest, error) {
	condition, err := parseCondition(r.Header)
	if err != nil {
		return store.PutRequest{}, err
	}
	hash, err := parseDigest(r.Header)
	if err != nil {
		return store.PutRequest{}, err
	}
	if r.Header.Get("Content-Range") != "" {
		return store.PutRequest{}, badRequestf("a part of an object cannot be stored")
	}
	if coding := r.Header.Get("Content-Encoding"); coding != "" && !strings.EqualFold(coding, "identity") {
		return store.PutRequest{}, &requestError{http.StatusUnsupportedMediaType, "Content-Encoding is not supported"}
	}
	return store.PutRequest{Name: name, Type: r.Header.Get("Content-Type"), Condition: condition, Hash: hash}, nil
}

// parseCondition reads the condition for a change: If-None-Match with a star or
// If-Match with one ETag.
func parseCondition(header http.Header) (store.Condition, error) {
	absent, match := header.Values("If-None-Match"), header.Values("If-Match")
	if len(absent)+len(match) > 1 {
		return store.Condition{}, badRequestf("only one condition can be used")
	}
	if header.Get("If-Modified-Since") != "" || header.Get("If-Unmodified-Since") != "" {
		return store.Condition{}, badRequestf("a change cannot depend on a date, use If-Match")
	}
	switch {
	case len(absent) == 1:
		if strings.TrimSpace(absent[0]) != "*" {
			return store.Condition{}, badRequestf("If-None-Match must be * for a change")
		}
		return store.Condition{Absent: true}, nil
	case len(match) == 1:
		hash, err := parseETag(match[0])
		if err != nil {
			return store.Condition{}, err
		}
		return store.Condition{Match: &hash}, nil
	}
	return store.Condition{}, nil
}

func formatETag(hash store.Hash) string { return `"` + hash.String() + `"` }

func parseETag(text string) (store.Hash, error) {
	text, hasStart := strings.CutPrefix(strings.TrimSpace(text), `"`)
	text, hasEnd := strings.CutSuffix(text, `"`)
	hash, err := store.ParseHash(text)
	if !hasStart || !hasEnd || err != nil {
		return store.Hash{}, badRequestf("If-Match must be one ETag of this server, in quotation marks")
	}
	return hash, nil
}

// parseDigest returns the SHA-256 in the Content-Digest header (RFC 9530), or nil
// without that header.
func parseDigest(header http.Header) (*store.Hash, error) {
	values := header.Values("Content-Digest")
	if len(values) == 0 {
		return nil, nil
	}
	var found *store.Hash
	for member := range strings.SplitSeq(strings.Join(values, ","), ",") {
		algorithm, value, _ := strings.Cut(strings.TrimSpace(member), "=")
		if algorithm != "sha-256" {
			continue
		}
		value, hasStart := strings.CutPrefix(value, ":")
		value, hasEnd := strings.CutSuffix(value, ":")
		digest, err := base64.StdEncoding.Strict().DecodeString(value)
		if !hasStart || !hasEnd || err != nil || len(digest) != len(store.Hash{}) || found != nil {
			return nil, badRequestf("Content-Digest must have the form sha-256=:BASE64:")
		}
		found = new(store.Hash(digest))
	}
	if found == nil {
		return nil, badRequestf("Content-Digest must contain sha-256")
	}
	return found, nil
}
