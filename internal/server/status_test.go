package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/nyasuto/kura/internal/store"
)

func TestStatus(t *testing.T) {
	s := newTestServer(t, 1000)
	s.put("a", "first").expect(t, "put", http.StatusCreated)
	s.put("b", "first").expect(t, "put", http.StatusCreated)
	s.do(http.MethodDelete, objectsPath+"b", nil).expect(t, "delete", http.StatusNoContent)

	got := s.do(http.MethodGet, statusPath, nil)
	got.expect(t, "GET", http.StatusOK)
	want := `{"objects":1,"bytes":5,"deleted":1,"contents":1,"content_bytes":5,"damaged":0,"last_check":null}` + "\n"
	if got.body != want {
		t.Errorf("got %s, want %s", got.body, want)
	}
	s.do(http.MethodHead, statusPath, nil).expect(t, "HEAD", http.StatusOK)
	s.do(http.MethodGet, statusPath, nil, "Authorization", "").expect(t, "without key", http.StatusUnauthorized)
	refused := s.do(http.MethodPut, statusPath, strings.NewReader("x"))
	refused.expect(t, "PUT", http.StatusMethodNotAllowed)
	if allowed := refused.header.Get("Allow"); allowed != "GET, HEAD" {
		t.Errorf("Allow is %q", allowed)
	}
}

func TestStatusAfterCheck(t *testing.T) {
	started := time.Date(2026, 12, 28, 1, 2, 3, 0, time.UTC)
	got, err := json.Marshal(newStatusAnswer(store.Status{Damaged: 3, LastCheck: &store.Report{
		Started: started, Finished: started.Add(time.Second),
		RecordProblems: 1, ContentProblems: 2, Unused: 4, UnusedBytes: 5,
	}}))
	want := `{"objects":0,"bytes":0,"deleted":0,"contents":0,"content_bytes":0,"damaged":3,"last_check":` +
		`{"started":"2026-12-28T01:02:03Z","finished":"2026-12-28T01:02:04Z","problems":3,"unused":4,"unused_bytes":5}}`
	if err != nil || string(got) != want {
		t.Errorf("got %s, %v, want %s", got, err, want)
	}
}
