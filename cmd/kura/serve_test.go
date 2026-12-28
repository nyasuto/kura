package main

import (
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

func TestServeUntilDoneWaitsAfterFailures(t *testing.T) {
	tests := []struct {
		name string
		fail func(listener net.Listener, stop func(), storeFailed chan struct{})
		want error
	}{
		{"store", func(_ net.Listener, _ func(), failed chan struct{}) { close(failed) }, store.ErrFailed},
		{"store, while shutting down", func(_ net.Listener, stop func(), failed chan struct{}) {
			stop()
			time.Sleep(50 * time.Millisecond) // To be in the middle of it
			close(failed)
		}, store.ErrFailed},
		{"listener", func(l net.Listener, _ func(), _ chan struct{}) { _ = l.Close() }, net.ErrClosed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			started, finish, storeFailed := make(chan struct{}), make(chan struct{}), make(chan struct{})
			handler := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				close(started)
				<-finish
			})
			stopped := make(chan error, 1)
			go func() { stopped <- serveUntilDone(ctx, listener, handler, storeFailed, log.New(io.Discard, "", 0)) }()
			go func() {
				if response, err := http.Get("http://" + listener.Addr().String()); err == nil {
					_ = response.Body.Close()
				}
			}()

			<-started
			tt.fail(listener, stop, storeFailed)
			select {
			case err := <-stopped:
				t.Errorf("returned %v while a handler was running", err)
			case <-time.After(100 * time.Millisecond):
			}
			close(finish)
			if err := <-stopped; !errors.Is(err, tt.want) {
				t.Errorf("got %v, want %v", err, tt.want)
			}
		})
	}
}
