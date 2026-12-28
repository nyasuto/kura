package store

import (
	"bytes"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"testing/iotest"
)

// damages are ways to change the content in a blob, which has at least 3 bytes.
var damages = map[string]func(content []byte) []byte{
	"first byte":  func(c []byte) []byte { c[0] ^= 1; return c },
	"middle byte": func(c []byte) []byte { c[len(c)/2] ^= 1; return c },
	"last byte":   func(c []byte) []byte { c[len(c)-1] ^= 1; return c },
	"cut off":     func(c []byte) []byte { return c[:len(c)-1] },
	"longer":      func(c []byte) []byte { return append(c, 'x') },
	"empty":       func([]byte) []byte { return nil },
}

func damageBlob(t *testing.T, s *Store, hash Hash, damage func([]byte) []byte) {
	t.Helper()
	path := s.layout.blob(hash)
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, damage(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDamagedContentNeverReadsCompletely(t *testing.T) {
	for name, damage := range damages {
		for _, content := range []string{"abc", strings.Repeat("x", 100_000)} {
			s, _ := openTemp(t)
			record := mustPut(t, s, "a", content)
			damageBlob(t, s, record.Hash, damage)

			got, err := read(s, "a")
			if !errors.Is(err, ErrDamaged) || len(got) >= len(content) {
				t.Errorf("%s of %d bytes: read %d bytes, %v", name, len(content), len(got), err)
			}
			if damaged := s.Damage(); damaged == nil || !strings.Contains(damaged.Error(), `"a"`) {
				t.Errorf("%s of %d bytes: Damage returns %v", name, len(content), damaged)
			}

			mustPut(t, s, "b", content) // The same content under another name
			if got, err := read(s, "a"); got != content || err != nil {
				t.Errorf("%s of %d bytes: after the repair read %d bytes, %v", name, len(content), len(got), err)
			}
			if err := s.Damage(); err != nil {
				t.Errorf("%s of %d bytes: Damage returns %v after the repair", name, len(content), err)
			}
		}
	}
}

func TestContentThatShrinksWhileReading(t *testing.T) {
	s, _ := openTemp(t)
	record := mustPut(t, s, "a", "content")
	object, err := s.Get("a")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = object.Content.Close() }()
	if err := os.Truncate(s.layout.blob(record.Hash), 3); err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(object.Content); !errors.Is(err, ErrDamaged) || string(got) != "con" {
		t.Errorf("read %q, %v", got, err)
	}
	if !errors.Is(object.Content.Err(), ErrDamaged) {
		t.Errorf("Err returns %v", object.Content.Err())
	}
}

func TestContentReadsAndSeeks(t *testing.T) {
	s, _ := openTemp(t)
	want := bytes.Repeat([]byte("0123456789"), 100)
	mustPut(t, s, "a", string(want))
	object, err := s.Get("a")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = object.Content.Close() }()
	if err := iotest.TestReader(object.Content, want); err != nil {
		t.Error(err)
	}
	if err := object.Content.Err(); err != nil {
		t.Error(err)
	}
}

// Reading a part and then everything must still find damage.
func TestDamageIsFoundAfterSeeking(t *testing.T) {
	s, _ := openTemp(t)
	record := mustPut(t, s, "a", "content")
	damageBlob(t, s, record.Hash, damages["first byte"])
	object, err := s.Get("a")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = object.Content.Close() }()
	if _, err := io.CopyN(io.Discard, object.Content, 3); err != nil {
		t.Fatal(err)
	}
	if _, err := object.Content.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(object.Content); !errors.Is(err, ErrDamaged) {
		t.Errorf("got %v, want ErrDamaged", err)
	}
}
