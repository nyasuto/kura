package server

import (
	"io"
	"net/http"
	"time"
)

// limitStalls cuts off a client that sends nothing of its request body for the
// given time. Reading the body then fails with os.ErrDeadlineExceeded. Without it such a client holds its connection forever, even if the
// handler does not read the body: net/http reads the rest before it answers.
func limitStalls(handler http.Handler, timeout time.Duration) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil && r.Body != http.NoBody {
			body := &stallingBody{ReadCloser: r.Body, conn: http.NewResponseController(w), timeout: timeout}
			if err := body.extend(); err != nil {
				http.Error(w, "failed to limit the time of the request", http.StatusInternalServerError)
				return
			}
			r.Body = body
		}
		handler.ServeHTTP(w, r)
	})
}

type stallingBody struct {
	io.ReadCloser
	conn    *http.ResponseController
	timeout time.Duration
}

func (b *stallingBody) extend() error {
	return b.conn.SetReadDeadline(time.Now().Add(b.timeout))
}

func (b *stallingBody) Read(p []byte) (int, error) {
	if err := b.extend(); err != nil {
		return 0, err
	}
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF {
		// The handler may take its time now
		if err := b.conn.SetReadDeadline(time.Time{}); err != nil {
			return n, err
		}
	}
	return n, err
}
