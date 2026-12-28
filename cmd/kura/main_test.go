package main

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestRunExitCodes(t *testing.T) {
	data := t.TempDir()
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
		{"check without data", []string{"check"}, exitUsage},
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

	lines := bufio.NewScanner(logReader)
	if !lines.Scan() {
		t.Fatal("the server logged nothing")
	}
	_, addr, found := strings.Cut(lines.Text(), "listening on ")
	if !found {
		t.Fatalf("unexpected first log line: %s", lines.Text())
	}
	go func() { _, _ = io.Copy(io.Discard, logReader) }()

	response, err := http.Get("http://" + addr + "/")
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()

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
