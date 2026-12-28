package server

import (
	"net/http"
	"time"

	"github.com/nyasuto/kura/internal/store"
)

// statusAnswer is the JSON that a status request returns.
type statusAnswer struct {
	Objects      int          `json:"objects"`
	Bytes        int64        `json:"bytes"`
	Deleted      int          `json:"deleted"`
	Contents     int          `json:"contents"`
	ContentBytes int64        `json:"content_bytes"`
	Damaged      int          `json:"damaged"`
	LastCheck    *checkResult `json:"last_check"` // null before the first one
}

type checkResult struct {
	Started     time.Time `json:"started"`
	Finished    time.Time `json:"finished"`
	Problems    int       `json:"problems"`
	Unused      int       `json:"unused"`
	UnusedBytes int64     `json:"unused_bytes"`
}

func (s *server) serveStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		s.answerError(w, r, methodNotAllowed(w, "GET, HEAD"))
		return
	}
	status, err := s.store.Status()
	if err != nil {
		s.answerError(w, r, err)
		return
	}
	s.answerJSON(w, r, newStatusAnswer(status))
}

func newStatusAnswer(status store.Status) statusAnswer {
	answer := statusAnswer{
		Objects: status.Objects, Bytes: status.Bytes, Deleted: status.Deleted,
		Contents: status.Contents, ContentBytes: status.ContentBytes, Damaged: status.Damaged,
	}
	if check := status.LastCheck; check != nil {
		answer.LastCheck = &checkResult{
			Started: check.Started, Finished: check.Finished, Problems: check.Problems(),
			Unused: check.Unused, UnusedBytes: check.UnusedBytes,
		}
	}
	return answer
}
