// Package server offers a store over HTTP. Chapter 4 of DESIGN.md describes the
// requests.
package server

import (
	"crypto/sha256"
	"crypto/subtle"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/nyasuto/kura/internal/store"
)

const objectsPath = "/v1/objects/"

// Config holds the settings of the server.
type Config struct {
	Key       string // Clients must send it as "Authorization: Bearer <key>"; without one all are refused
	MaxObject int64  // Size limit of one object in bytes
	// StallTimeout is how long a client may send nothing of its request body.
	StallTimeout time.Duration
	Logger       *log.Logger
}

type server struct {
	store  *store.Store
	config Config
}

// New returns a handler that serves the objects in s.
func New(s *store.Store, config Config) http.Handler {
	return limitStalls(&server{store: s, config: config}, config.StallTimeout)
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "missing or wrong key", http.StatusUnauthorized)
		return
	}
	// Not an http.ServeMux: it redirects "a//b" and "a/../b" to other names, and
	// a client that follows would change another object
	if name, ok := strings.CutPrefix(r.URL.Path, objectsPath); ok {
		s.serveObject(w, r, name)
		return
	}
	http.Error(w, "no such path", http.StatusNotFound)
}

func (s *server) authorized(r *http.Request) bool {
	scheme, key, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	// Comparing hashes takes the same time whatever the key and its length are
	got, want := sha256.Sum256([]byte(key)), sha256.Sum256([]byte(s.config.Key))
	return s.config.Key != "" && strings.EqualFold(scheme, "Bearer") && subtle.ConstantTimeCompare(got[:], want[:]) == 1
}
