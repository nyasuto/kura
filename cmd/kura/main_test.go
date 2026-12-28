package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nyasuto/kura/internal/store"
)

func TestRunExitCodes(t *testing.T) {
	data := t.TempDir()
	missing := filepath.Join(data, "missing")
	tests := []struct {
		name string
		args []string
		want int
	}{
		{"no command", nil, exitUsage},
		{"unknown command", []string{"sweep"}, exitUsage},
		{"help", []string{"help"}, exitOK},
		{"help of a command", []string{"serve", "-help"}, exitOK},
		{"missing option", []string{"serve"}, exitUsage},
		{"empty key", []string{"serve", "-data", data, "-key-file", writeKey(t, "")}, exitFailure},
		{"missing data directory", []string{"serve", "-data", missing, "-key-file", writeKey(t, "secret")}, exitFailure},
		{"check without data", []string{"check"}, exitUsage},
		{"check of a missing directory", []string{"check", "-data", missing}, exitFailure},
		{"check of an empty directory", []string{"check", "-data", data}, exitFailure},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			got := run(t.Context(), tt.args, &stdout, &stderr)
			if got != tt.want {
				t.Errorf("got exit code %d, want %d", got, tt.want)
			}
			// An error must come with a reason, and help must not look like one
			if (stderr.Len() > 0) != (tt.want != exitOK) {
				t.Errorf("exit code %d, but stderr is %q", got, stderr.String())
			}
		})
	}
	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the missing data directory was created: %v", err)
	}
}

// startServer runs "kura serve" with a new store and more arguments, and returns
// its address and its exit code to come.
//
// Nothing may be logged once run has returned: whatever still ran then would use a
// store that is closed.
func startServer(t *testing.T, ctx context.Context, data string, args ...string) (addr string, exit <-chan int) {
	t.Helper()
	logReader, logPipe := io.Pipe()
	var ended atomic.Bool
	logWriter := writerFunc(func(p []byte) (int, error) {
		if ended.Load() {
			t.Errorf("logged after the end: %s", p)
		}
		return logPipe.Write(p)
	})
	args = append([]string{"serve", "-data", data, "-key-file", writeKey(t, "secret"), "-addr", "127.0.0.1:0"}, args...)
	code := make(chan int, 1)
	go func() {
		result := run(ctx, args, io.Discard, logWriter)
		ended.Store(true)
		_ = logPipe.Close()
		time.Sleep(10 * time.Millisecond) // For whatever still runs
		code <- result
	}()

	for lines := bufio.NewScanner(logReader); addr == ""; {
		if !lines.Scan() {
			t.Fatal("the server ended without listening")
		}
		_, addr, _ = strings.Cut(lines.Text(), "listening on ")
	}
	go func() { _, _ = io.Copy(io.Discard, logReader) }()
	return addr, code
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func waitForExit(t *testing.T, exit <-chan int, want int) {
	t.Helper()
	select {
	case code := <-exit:
		if code != want {
			t.Errorf("got exit code %d, want %d", code, want)
		}
	case <-time.After(testTimeout):
		t.Fatal("the server did not stop")
	}
}

// send returns the status, or 0 if there was no answer.
func send(t *testing.T, method, addr, content string) int {
	t.Helper()
	request, err := http.NewRequest(method, "http://"+addr+"/v1/objects/a", strings.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer secret")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return 0
	}
	_ = response.Body.Close()
	return response.StatusCode
}

func TestServeAnswersAndStops(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	addr, exit := startServer(t, ctx, t.TempDir(), "-max-object", "7")
	if !strings.HasPrefix(addr, "127.0.0.1:") {
		t.Errorf("listening on %s instead of the given address", addr)
	}
	for _, step := range []struct {
		method, content string
		want            int
	}{
		{http.MethodPut, "content", http.StatusCreated},
		{http.MethodPut, "too large", http.StatusRequestEntityTooLarge},
		{http.MethodGet, "", http.StatusOK},
	} {
		if got := send(t, step.method, addr, step.content); got != step.want {
			t.Errorf("%s %q: got status %d, want %d", step.method, step.content, got, step.want)
		}
	}
	stop()
	waitForExit(t, exit, exitOK)
}

func TestServeSweeps(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	data := t.TempDir()
	addr, exit := startServer(t, ctx, data, "-sweep-interval", "10ms")
	for _, content := range []string{"old", "new"} {
		send(t, http.MethodPut, addr, content)
	}
	for deadline := time.Now().Add(testTimeout); ; time.Sleep(time.Millisecond) {
		blobs, err := filepath.Glob(filepath.Join(data, "blobs", "*", "*"))
		if err != nil {
			t.Fatal(err)
		}
		if len(blobs) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("still there: %q", blobs)
		}
	}
	if got := send(t, http.MethodGet, addr, ""); got != http.StatusOK {
		t.Errorf("the object is gone: status %d", got)
	}
	stop()
	waitForExit(t, exit, exitOK)
}

func TestServeEndsWhenTheDiskFails(t *testing.T) {
	data := t.TempDir()
	addr, exit := startServer(t, t.Context(), data, "-check-interval", "1ms")
	// A folder in the place of the content makes the rename fail
	hash := store.Hash(sha256.Sum256([]byte("content"))).String()
	if err := os.Mkdir(filepath.Join(data, "blobs", hash[:2], hash), 0o700); err != nil {
		t.Fatal(err)
	}
	if status := send(t, http.MethodPut, addr, "content"); status != 0 && status != http.StatusInternalServerError {
		t.Errorf("got status %d", status)
	}
	waitForExit(t, exit, exitFailure)
}
