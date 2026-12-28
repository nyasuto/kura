package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
		{"check", []string{"check", "-data", data}, exitFailure}, // Not implemented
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

func TestServeAnswersAndStops(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	logReader, logWriter := io.Pipe()
	args := []string{"serve", "-data", t.TempDir(), "-key-file", writeKey(t, "secret"), "-addr", "127.0.0.1:0"}

	exit := make(chan int, 1)
	go func() {
		exit <- run(ctx, args, io.Discard, logWriter)
		_ = logWriter.Close()
	}()

	var addr string
	for lines := bufio.NewScanner(logReader); addr == ""; {
		if !lines.Scan() {
			t.Fatal("the server ended without listening")
		}
		_, addr, _ = strings.Cut(lines.Text(), "listening on ")
	}
	if !strings.HasPrefix(addr, "127.0.0.1:") {
		t.Errorf("listening on %s instead of the given address", addr)
	}
	go func() { _, _ = io.Copy(io.Discard, logReader) }()

	for _, method := range []string{http.MethodPut, http.MethodGet} {
		request, err := http.NewRequest(method, "http://"+addr+"/v1/objects/a", strings.NewReader("content"))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer secret")
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		if response.StatusCode >= 300 {
			t.Errorf("%s: got status %d", method, response.StatusCode)
		}
	}

	stop()
	select {
	case code := <-exit:
		if code != exitOK {
			t.Errorf("got exit code %d, want %d", code, exitOK)
		}
	case <-time.After(2 * shutdownTimeout):
		t.Fatal("the server did not stop")
	}
}
