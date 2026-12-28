package main

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nyasuto/kura/internal/store"
)

func TestCheckTellsAboutDamage(t *testing.T) {
	data := t.TempDir()
	objects, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b"} {
		if _, _, err := objects.Put(store.PutRequest{Name: name, Body: strings.NewReader(name)}); err != nil {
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
	expect("healthy", exitOK, 0, "checked 2 records and 2 contents (2 bytes): 0 problems")

	err = filepath.WalkDir(filepath.Join(data, "blobs"), func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		return os.WriteFile(path, []byte("x"), 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}
	expect("damaged", exitFailure, 2, "found 2 problems")
}

func TestCheckRegularly(t *testing.T) {
	objects, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = objects.Close() }()
	ctx, stop := context.WithTimeout(t.Context(), testTimeout)
	defer stop()
	lines := make(chan string)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		checkRegularly(ctx, objects, time.Millisecond, log.New(writerFunc(func(p []byte) (int, error) {
			select {
			case lines <- string(p):
			case <-ctx.Done():
			}
			return len(p), nil
		}), "", 0))
	}()
	for range 3 {
		select {
		case line := <-lines:
			if !strings.Contains(line, "0 problems") {
				t.Errorf("logged %q", line)
			}
		case <-ctx.Done():
			t.Fatal("there was no check")
		}
	}
	stop()
	<-ended
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Error("the checks did not end")
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }
