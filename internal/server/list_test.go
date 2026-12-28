package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nyasuto/kura/internal/store"
)

func (s testServer) list(query string) listAnswer {
	s.t.Helper()
	got := s.do(http.MethodGet, listPath+"?"+query, nil)
	got.expect(s.t, "list "+query, http.StatusOK)
	var answer listAnswer
	if err := json.Unmarshal([]byte(got.body), &answer); err != nil {
		s.t.Fatalf("%v in %s", err, got.body)
	}
	return answer
}

func TestList(t *testing.T) {
	s := newTestServer(t, 1000)
	if got := s.do(http.MethodGet, listPath, nil); got.body != "{\"objects\":[]}\n" || got.header.Get("Content-Type") != "application/json" {
		t.Errorf("empty store: got %s with headers %v", got.body, got.header)
	}
	names := []string{"a", "folder/1", "folder/<&>?#%+ \u2028\"", "folder/荷物"}
	for _, name := range names {
		s.put(url.PathEscape(name), "first").expect(t, name, http.StatusCreated)
	}
	s.put("folder/gone", "first").expect(t, "put", http.StatusCreated)
	s.do(http.MethodDelete, objectsPath+"folder/gone", nil).expect(t, "delete", http.StatusNoContent)

	var got []string
	after := ""
	for range names {
		page := s.list("prefix=folder/&limit=1&after=" + url.QueryEscape(after))
		if len(page.Objects) != 1 {
			t.Fatalf("got page %+v", page)
		}
		object := page.Objects[0]
		if object.ETag != etagOfFirst || object.Size != 5 || object.Version != 1 || time.Since(object.Modified) > time.Minute {
			t.Errorf("got %+v", object)
		}
		got = append(got, object.Name)
		if page.Next == "" {
			break
		}
		after = page.Next
	}
	if !slices.Equal(got, names[1:]) {
		t.Errorf("got %q, want %q", got, names[1:])
	}
	if all := s.list(""); len(all.Objects) != len(names) || all.Next != "" {
		t.Errorf("without parameters: got %+v", all)
	}
}

func TestListRefuses(t *testing.T) {
	s := newTestServer(t, 1000)
	for _, query := range []string{
		"limit=0", "limit=-1", "limit=1001", "limit=x", "limit=", "prefix=a&prefix=b", "perfix=a", "prefix=%zz", "a;b", "after=a&x",
	} {
		s.do(http.MethodGet, listPath+"?"+query, nil).expect(t, query, http.StatusBadRequest)
	}
	s.do(http.MethodHead, listPath, nil).expect(t, "HEAD", http.StatusOK)
	got := s.do(http.MethodPut, listPath, strings.NewReader("x"))
	got.expect(t, "PUT", http.StatusMethodNotAllowed)
	if got.header.Get("Allow") != "GET, HEAD" {
		t.Errorf("Allow is %q", got.header.Get("Allow"))
	}
	s.do(http.MethodGet, listPath, nil, "Authorization", "").expect(t, "without key", http.StatusUnauthorized)
}

func TestPageHasAtMostThousandObjects(t *testing.T) {
	page := store.Page{Records: make([]store.Record, maxPage), More: true, Unreadable: 2}
	for i := range page.Records {
		page.Records[i].Name = fmt.Sprint(i)
	}
	if got := newListAnswer(page); got.Next != "999" || got.Unreadable != 2 {
		t.Errorf("got next %q and %d unreadable", got.Next, got.Unreadable)
	}
	if query, err := parseListQuery(""); err != nil || query.limit != maxPage {
		t.Errorf("got %+v, %v", query, err)
	}
}
