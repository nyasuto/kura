package server

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/nyasuto/kura/internal/store"
)

const maxPage = 1000

// listAnswer is the JSON that a list request returns.
type listAnswer struct {
	Objects []listedObject `json:"objects"`
	// Next is the value of the parameter after for the next page. It is missing on
	// the last page.
	Next string `json:"next,omitempty"`
	// Unreadable is the number of damaged records in the whole store. Their names
	// are unknown, so that objects may be missing in any list.
	Unreadable int `json:"unreadable,omitempty"`
}

type listedObject struct {
	Name     string    `json:"name"`
	ETag     string    `json:"etag"` // As in the header, with quotation marks
	Size     int64     `json:"size"`
	Version  uint64    `json:"version"`
	Modified time.Time `json:"modified"`
}

type listQuery struct {
	prefix, after string
	limit         int
}

func (s *server) serveList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		s.answerError(w, r, methodNotAllowed(w, "GET, HEAD"))
		return
	}
	query, err := parseListQuery(r.URL.RawQuery)
	if err != nil {
		s.answerError(w, r, err)
		return
	}
	page, err := s.store.List(query.prefix, query.after, query.limit)
	if err != nil {
		s.answerError(w, r, err)
		return
	}
	s.answerJSON(w, r, newListAnswer(page))
}

func newListAnswer(page store.Page) listAnswer {
	answer := listAnswer{Objects: make([]listedObject, 0, len(page.Records)), Unreadable: page.Unreadable}
	for _, record := range page.Records {
		answer.Objects = append(answer.Objects, listedObject{
			Name: record.Name, ETag: formatETag(record.Hash), Size: record.Size,
			Version: record.Version, Modified: record.Modified,
		})
	}
	if page.More {
		answer.Next = page.Records[len(page.Records)-1].Name
	}
	return answer
}

// parseListQuery refuses everything it does not know. A mistyped prefix would
// otherwise list all objects.
func parseListQuery(text string) (listQuery, error) {
	query := listQuery{limit: maxPage}
	values, err := url.ParseQuery(text)
	if err != nil {
		return listQuery{}, badRequestf("the query is malformed")
	}
	for name, value := range values {
		if len(value) != 1 {
			return listQuery{}, badRequestf("the parameter %q is given twice", name)
		}
		switch name {
		case "prefix":
			query.prefix = value[0]
		case "after":
			query.after = value[0]
		case "limit":
			query.limit, err = strconv.Atoi(value[0])
			if err != nil || query.limit < 1 || query.limit > maxPage {
				return listQuery{}, badRequestf("limit must be a number from 1 to %d", maxPage)
			}
		default:
			return listQuery{}, badRequestf("unknown parameter %q", name)
		}
	}
	return query, nil
}

func (s *server) answerJSON(w http.ResponseWriter, r *http.Request, value any) {
	data, err := json.Marshal(value)
	if err != nil {
		s.answerError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(append(data, '\n')) // Fails only if the client is gone
}
