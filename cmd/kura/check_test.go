package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nyasuto/kura/internal/store"
)

func TestCheckTellsAboutDamage(t *testing.T) {
	data := t.TempDir()
	objects, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b"} {
		if _, _, err := objects.Put(store.PutRequest{Name: name, Body: strings.NewReader("a")}); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(when string, wantCode, wantLines int, wantErr string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), []string{"check", "-data", data}, &stdout, &stderr)
		if code != wantCode || strings.Count(stdout.String(), "\n") != wantLines || !strings.Contains(stderr.String(), wantErr) {
			t.Errorf("%s: got exit code %d with output %q and %q", when, code, &stdout, &stderr)
		}
	}
	expect("in use", exitFailure, 0, store.ErrInUse.Error())
	if err := objects.Close(); err != nil {
		t.Fatal(err)
	}
	expect("healthy", exitOK, 0, "checked 2 records and 1 contents (1 bytes): 0 problems")

	if err := os.WriteFile(onlyBlob(t, data), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	expect("damaged", exitFailure, 2, "found 2 problems")
}

func TestServeChecksRegularly(t *testing.T) {
	data := t.TempDir()
	objects, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := objects.Put(store.PutRequest{Name: "a", Body: strings.NewReader("x")}); err != nil {
		t.Fatal(err)
	}
	if err := objects.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(onlyBlob(t, data), []byte("y"), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, stop := context.WithTimeout(t.Context(), testTimeout)
	defer stop()
	logReader, logWriter := io.Pipe()
	exit := make(chan int, 1)
	go func() {
		exit <- run(ctx, []string{
			"serve", "-data", data, "-key-file", writeKey(t, "secret"), "-addr", "127.0.0.1:0", "-check-interval", "10ms",
		}, io.Discard, logWriter)
		_ = logWriter.Close()
	}()
	problems, summaries := 0, 0
	for lines := bufio.NewScanner(logReader); lines.Scan(); {
		if strings.Contains(lines.Text(), `check: object "a": `) {
			problems++
		}
		if strings.Contains(lines.Text(), ": 1 problems; ") {
			summaries++
		}
		if summaries == 3 {
			stop()
		}
	}
	if problems < 3 || summaries < 3 {
		t.Errorf("the log has %d problems and %d summaries", problems, summaries)
	}
	waitForExit(t, exit, exitOK)
}

func TestFailedCheckIsLogged(t *testing.T) {
	check := func(context.Context, func(string)) (store.Report, error) { return store.Report{}, errors.New("reason") }
	var logged bytes.Buffer
	logCheck(t.Context(), check, log.New(&logged, "", 0))
	if logged.String() != "failed to check the store: reason\n" {
		t.Errorf("logged %q", &logged)
	}
	logged.Reset()
	ctx, stop := context.WithCancel(t.Context())
	stop()
	logCheck(ctx, check, log.New(&logged, "", 0))
	if logged.Len() > 0 {
		t.Errorf("logged %q while shutting down", &logged)
	}
}

// onlyBlob returns the path of the only content in the data directory.
func onlyBlob(t *testing.T, data string) string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(data, "blobs", "*", "*"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("got %q, %v", paths, err)
	}
	return paths[0]
}
