package store

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"syscall"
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
	object, err := s.Get(t.Context(), "a")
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
	object, err := s.Get(t.Context(), "a")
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

// readParts reads the content in the given order of offsets, each up to the next
// higher one, as a client with several requests does.
func readParts(s *Store, name string, size int64, offsets ...int64) (complete bool, err error) {
	for _, offset := range offsets {
		end := size
		for _, other := range offsets {
			if other > offset {
				end = min(end, other)
			}
		}
		object, err := s.Get(context.Background(), name)
		if err != nil {
			return false, err
		}
		_, err = object.Content.Seek(offset, io.SeekStart)
		if err == nil {
			_, err = io.CopyN(io.Discard, object.Content, end-offset)
		}
		_ = object.Content.Close()
		if err != nil {
			return false, err
		}
	}
	return true, nil
}

func TestDamagedContentIsNeverCompleteInParts(t *testing.T) {
	const size = 100_000
	for name, offsets := range map[string][]int64{
		"continued":           {0, 90_000},
		"last byte alone":     {0, size - 1},
		"from the end":        {size - 1, 50_000, 0},
		"in parallel, mixed":  {50_000, 0, 75_000, 25_000},
		"overlapping nothing": {0},
	} {
		s, _ := openTemp(t)
		record := mustPut(t, s, "a", strings.Repeat("x", size))
		if complete, err := readParts(s, "a", size, offsets...); !complete {
			t.Errorf("%s: intact content: %v", name, err)
		}
		damageBlob(t, s, record.Hash, damages["first byte"])
		if complete, err := readParts(s, "a", size, offsets...); complete || !errors.Is(err, ErrDamaged) {
			t.Errorf("%s: complete %v, %v", name, complete, err)
		}
	}
}

func TestDamageIsAttributedToObjects(t *testing.T) {
	s, _ := openTemp(t)
	hash := mustPut(t, s, "a", "content").Hash
	mustPut(t, s, "b", "content")
	mustPut(t, s, "c", "intact")
	damageBlob(t, s, hash, damages["first byte"])
	if _, err := read(s, "a"); !errors.Is(err, ErrDamaged) {
		t.Fatal(err)
	}
	check := func(step string, names ...string) {
		t.Helper()
		var lines []string
		if err := s.Damage(); err != nil {
			lines = strings.Split(err.Error(), "\n")
		}
		if len(lines) != len(names) {
			t.Errorf("%s: got %q, want lines for %q", step, lines, names)
			return
		}
		for i, name := range names {
			if !strings.Contains(lines[i], `"`+name+`"`) {
				t.Errorf("%s: got %q, want %q", step, lines[i], name)
			}
		}
	}
	check("read by one name", "a", "b")
	mustPut(t, s, "a", "other")
	check("one replaced", "b")
	if err := s.Delete("b", Condition{}); err != nil {
		t.Fatal(err)
	}
	check("the other deleted")
}

func TestLateReaderDoesNotReportRepairedContent(t *testing.T) {
	s, _ := openTemp(t)
	record := mustPut(t, s, "a", "content")
	damageBlob(t, s, record.Hash, damages["first byte"])
	object, err := s.Get(t.Context(), "a")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = object.Content.Close() }()
	mustPut(t, s, "a", "content")
	if _, err := io.ReadAll(object.Content); !errors.Is(err, ErrDamaged) {
		t.Errorf("the damaged file reads without an error: %v", err)
	}
	if err := s.Damage(); err != nil {
		t.Errorf("Damage returns %v after the repair", err)
	}
}

func TestRepairCountsEvenIfTheRecordCannotBeWritten(t *testing.T) {
	d := newCrashDisk(t.TempDir())
	s := mustOpen(t, d)
	record := mustPut(t, s, "a", "content")
	damageBlob(t, s, record.Hash, damages["first byte"])
	if _, err := read(s, "a"); !errors.Is(err, ErrDamaged) {
		t.Fatal(err)
	}
	renamed := false
	d.fail = func(int) error {
		if renamed {
			return syscall.ENOSPC
		}
		renamed = d.steps[len(d.steps)-1] == "sync folder "+blobsName
		return nil
	}
	if _, _, err := s.Put(PutRequest{Name: "a", Body: strings.NewReader("content")}); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("got %v, want ErrNoSpace", err)
	}
	if got, err := read(s, "a"); got != "content" || err != nil || s.Damage() != nil {
		t.Errorf("read %q, %v, Damage returns %v", got, err, s.Damage())
	}
}

func TestReadErrorCountsAsDamage(t *testing.T) {
	s, _ := openTemp(t)
	mustPut(t, s, "a", "content")
	object, err := s.Get(t.Context(), "a")
	if err != nil {
		t.Fatal(err)
	}
	_ = object.Content.file.Close() // The nearest thing to a broken disk
	if _, err := io.ReadAll(object.Content); !errors.Is(err, ErrDamaged) {
		t.Errorf("got %v, want ErrDamaged", err)
	}
}

// endingContext is done after its error was looked at a few times.
type endingContext struct {
	context.Context
	looks int
}

func (c *endingContext) Err() error {
	if c.looks--; c.looks < 0 {
		return context.Canceled
	}
	return nil
}

func TestReadingEndsWithTheContext(t *testing.T) {
	s, _ := openTemp(t)
	mustPut(t, s, "a", strings.Repeat("x", 100_000))
	for name, tt := range map[string]struct {
		offset int64
		looks  int
	}{
		"while reading":   {0, 0},
		"while verifying": {99_999, 1}, // The first look belongs to the last byte
	} {
		object, err := s.Get(&endingContext{t.Context(), tt.looks}, "a")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := object.Content.Seek(tt.offset, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		n, err := object.Content.Read(make([]byte, 10))
		if n != 0 || !errors.Is(err, context.Canceled) || errors.Is(err, ErrDamaged) || object.Content.Err() == nil {
			t.Errorf("%s: read %d bytes, %v", name, n, err)
		}
		_ = object.Content.Close()
	}
	if err := s.Damage(); err != nil {
		t.Errorf("Damage returns %v", err)
	}
}
