package server

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

func TestStalledUploadIsAnswered(t *testing.T) {
	s := newTestServer(t, 1000)
	if got := s.raw("PUT " + objectsPath + "a HTTP/1.1\r\nContent-Length: 5\r\n"); got != http.StatusRequestTimeout {
		t.Errorf("got status %d, want %d", got, http.StatusRequestTimeout)
	}
}

func TestLimitStalls(t *testing.T) {
	const timeout = 300 * time.Millisecond
	readAll := func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			http.Error(w, "incomplete", http.StatusBadRequest)
			return
		}
		time.Sleep(2 * timeout) // Work after the body must not count as a stall
		if r.Context().Err() != nil {
			http.Error(w, "cut off", http.StatusInternalServerError)
		}
	}
	ignoreBody := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }

	tests := []struct {
		name    string
		handler http.HandlerFunc
		send    int // Bytes of the body, one every third of the timeout; 6 are announced
		want    int
	}{
		{"stalled while reading", readAll, 2, http.StatusBadRequest},
		{"stalled and not read", ignoreBody, 0, http.StatusForbidden},
		{"slow but steady", readAll, 6, http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			server := &http.Server{Handler: limitStalls(tt.handler, timeout)}
			go func() { _ = server.Serve(listener) }()
			defer func() { _ = server.Close() }()

			conn, err := net.Dial("tcp", listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			_ = conn.SetDeadline(time.Now().Add(testTimeout))
			_, _ = io.WriteString(conn, "PUT / HTTP/1.1\r\nHost: kura\r\nContent-Length: 6\r\n\r\n")
			for range tt.send {
				time.Sleep(timeout / 3)
				_, _ = io.WriteString(conn, "x")
			}
			response, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				t.Fatal(err)
			}
			_ = response.Body.Close()
			if response.StatusCode != tt.want {
				t.Errorf("got status %d, want %d", response.StatusCode, tt.want)
			}
		})
	}
}
