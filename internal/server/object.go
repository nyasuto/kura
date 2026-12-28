package server

import (
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/nyasuto/kura/internal/store"
)

const defaultType = "application/octet-stream"

// serveObject answers the requests for a single object.
func (s *server) serveObject(w http.ResponseWriter, r *http.Request, name string) {
	if err := store.ValidateName(name); err != nil {
		s.answerError(w, r, err)
		return
	}
	// Most likely a name with a question mark that was not encoded
	if r.URL.RawQuery != "" || r.URL.ForceQuery {
		s.answerError(w, r, badRequestf("unexpected query (write ? in a name as %%3F)"))
		return
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		s.getObject(w, r, name)
	case http.MethodPut:
		s.putObject(w, r, name)
	case http.MethodDelete:
		s.deleteObject(w, r, name)
	default:
		s.answerError(w, r, methodNotAllowed(w, "GET, HEAD, PUT, DELETE"))
	}
}

func methodNotAllowed(w http.ResponseWriter, allowed string) error {
	w.Header().Set("Allow", allowed)
	return &requestError{http.StatusMethodNotAllowed, "method not allowed"}
}

func (s *server) getObject(w http.ResponseWriter, r *http.Request, name string) {
	object, err := s.store.Get(r.Context(), name)
	if err != nil {
		s.answerError(w, r, err)
		return
	}
	defer func() { _ = object.Content.Close() }()

	setRecordHeaders(w, object.Record)
	contentType := object.Record.Type
	if contentType == "" {
		contentType = defaultType
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// Several ranges in one answer may be ignored. ServeContent would read them in
	// a goroutine that can still be running when it returns
	if strings.Contains(r.Header.Get("Range"), ",") {
		r.Header.Del("Range")
	}
	// No modification time: dates in conditions are only exact to the second
	http.ServeContent(w, r, "", time.Time{}, object.Content)

	if err := object.Content.Err(); err != nil {
		if errors.Is(err, store.ErrDamaged) { // Otherwise the client is gone
			s.config.Logger.Printf("%s %q: %v", r.Method, r.URL.Path, err)
		}
		// The status may be on its way already. Closing the connection before the
		// announced length is the only way left to tell the client
		panic(http.ErrAbortHandler)
	}
}

func (s *server) putObject(w http.ResponseWriter, r *http.Request, name string) {
	request, err := parsePut(r, name)
	if err != nil {
		s.answerError(w, r, err)
		return
	}
	if r.ContentLength > s.config.MaxObject {
		s.answerError(w, r, &http.MaxBytesError{Limit: s.config.MaxObject})
		return
	}
	request.Body = http.MaxBytesReader(w, r.Body, s.config.MaxObject)

	record, created, err := s.store.Put(request)
	if err != nil {
		s.answerError(w, r, err)
		return
	}
	setRecordHeaders(w, record)
	if created {
		w.WriteHeader(http.StatusCreated)
	}
}

func (s *server) deleteObject(w http.ResponseWriter, r *http.Request, name string) {
	condition, err := parseCondition(r.Header)
	if err == nil && condition.Absent {
		err = badRequestf("If-None-Match cannot be used to delete")
	}
	if err == nil {
		err = s.store.Delete(name, condition)
	}
	if err != nil {
		s.answerError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func setRecordHeaders(w http.ResponseWriter, record store.Record) {
	w.Header().Set("ETag", formatETag(record.Hash))
	w.Header().Set("Kura-Version", strconv.FormatUint(record.Version, 10))
}

// answerError turns an error into a response.
func (s *server) answerError(w http.ResponseWriter, r *http.Request, err error) {
	s.discardBody(r)
	if failed, ok := errors.AsType[*store.ConditionError](err); ok && !failed.Current.Deleted {
		// Tells a client that repeats a request whether its content is there
		setRecordHeaders(w, failed.Current)
	}
	status, message := describeError(err)
	if status >= http.StatusInternalServerError {
		s.config.Logger.Printf("%s %q: %v", r.Method, r.URL.Path, err)
	}
	http.Error(w, message, status)
}

// discardBody reads what the client still sends. Closing the connection instead
// would leave clients that do not look for an answer before they have sent
// everything without one. nginx is among them, if it does not store the request.
//
// A client that asks first (Expect: 100-continue) does not send anything after a
// refusal. One that sends too much is cut off.
func (s *server) discardBody(r *http.Request) {
	if r.Header.Get("Expect") == "" && r.ContentLength <= s.config.MaxObject {
		_, _ = io.CopyN(io.Discard, r.Body, s.config.MaxObject)
	}
}

// describeError returns the status and the message for the client. The message of
// a server error leaves out the details, which go to the log.
func describeError(err error) (status int, message string) {
	if tooLarge, ok := errors.AsType[*http.MaxBytesError](err); ok {
		return http.StatusRequestEntityTooLarge,
			"object is larger than " + strconv.FormatInt(tooLarge.Limit, 10) + " bytes"
	}
	if _, ok := errors.AsType[*store.ConditionError](err); ok {
		return http.StatusPreconditionFailed, err.Error()
	}
	if refused, ok := errors.AsType[*requestError](err); ok {
		return refused.status, err.Error()
	}
	switch {
	case errors.Is(err, store.ErrInvalidName), errors.Is(err, store.ErrInvalidType), errors.Is(err, store.ErrHashMismatch):
		return http.StatusBadRequest, err.Error()
	case errors.Is(err, store.ErrNotFound):
		return http.StatusNotFound, err.Error()
	case errors.Is(err, store.ErrBody) && errors.Is(err, os.ErrDeadlineExceeded):
		return http.StatusRequestTimeout, "the content stopped arriving"
	case errors.Is(err, store.ErrBody):
		return http.StatusBadRequest, "the content is incomplete"
	case errors.Is(err, store.ErrNoSpace):
		return http.StatusInsufficientStorage, store.ErrNoSpace.Error()
	case errors.Is(err, store.ErrDamaged):
		return http.StatusInternalServerError, store.ErrDamaged.Error()
	case errors.Is(err, store.ErrFailed):
		return http.StatusInternalServerError, "the disk failed; it is unknown whether the change was stored"
	}
	return http.StatusInternalServerError, "internal error"
}
