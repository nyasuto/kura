package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/nyasuto/kura/internal/store"
)

const testTimeout = 30 * time.Second // Only reached if something is wrong

func TestServeUntilDoneFinishesRunningRequests(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()

	started, finish := make(chan struct{}), make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-finish
		_, _ = io.WriteString(w, "done")
	})
	stopped := make(chan error, 1)
	go func() { stopped <- serveUntilDone(ctx, listener, handler, nil, log.New(io.Discard, "", 0)) }()

	answer := make(chan string, 1)
	go func() {
		response, err := http.Get("http://" + listener.Addr().String())
		if err != nil {
			answer <- err.Error()
			return
		}
		defer func() { _ = response.Body.Close() }()
		body, err := io.ReadAll(response.Body)
		answer <- fmt.Sprintf("%s %v", body, err)
	}()

	<-started
	stop()
	select {
	case err := <-stopped:
		t.Fatalf("stopped before the running request was answered: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(finish)
	if got := <-answer; got != "done <nil>" {
		t.Errorf("the running request got %q", got)
	}
	if err := <-stopped; err != nil {
		t.Error(err)
	}
	if _, err := net.Dial("tcp", listener.Addr().String()); err == nil {
		t.Error("still accepting connections")
	}
}

func TestServeUntilDoneStopsWhenTheStoreFails(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	failed := make(chan struct{})
	close(failed)
	err = serveUntilDone(t.Context(), listener, http.NotFoundHandler(), failed, log.New(io.Discard, "", 0))
	if !errors.Is(err, store.ErrFailed) {
		t.Errorf("got %v, want ErrFailed", err)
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
