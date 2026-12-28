package store

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"
)

func openTemp(t *testing.T) (*Store, string) {
	t.Helper()
	dir := t.TempDir()
	return mustReopen(t, dir), dir
}

func mustReopen(t *testing.T, dir string) *Store {
	t.Helper()
	s, err := open(dir, unsyncedDisk{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func mustPut(t *testing.T, s *Store, name, content string) Record {
	t.Helper()
	record, _, err := s.Put(PutRequest{Name: name, Type: "text/plain", Body: strings.NewReader(content)})
	if err != nil {
		t.Fatal(err)
	}
	return record
}

func TestPutGetDelete(t *testing.T) {
	s, dir := openTemp(t)
	contents := []string{"first", "", strings.Repeat("large", 1<<18), "first"}
	for i, content := range contents {
		record, created, err := s.Put(PutRequest{Name: "荷物/a b", Type: "text/plain", Body: strings.NewReader(content)})
		if err != nil {
			t.Fatal(err)
		}
		if created != (i == 0) || record.Version != uint64(i+1) || record.Size != int64(len(content)) {
			t.Errorf("put %d: created %v, record %+v", i, created, record)
		}
		if got, err := read(s, "荷物/a b"); got != content || err != nil {
			t.Errorf("put %d: read %.20q, %v", i, got, err)
		}
	}
	for range 2 { // The second time there is nothing to delete
		if err := s.Delete("荷物/a b", Condition{}); err != nil {
			t.Fatal(err)
		}
		if got, err := read(s, "荷物/a b"); got != gone || err != nil {
			t.Errorf("after deleting: read %.20q, %v", got, err)
		}
	}
	mustPut(t, s, "other", "x")
	_ = s.Close()

	s = mustReopen(t, dir)
	record := mustPut(t, s, "荷物/a b", "back")
	if record.Version != 6 {
		t.Errorf("version after 4 puts, 1 delete, a restart and a put: %d, want 6", record.Version)
	}
}

func TestReopenKeepsRecords(t *testing.T) {
	s, dir := openTemp(t)
	want := mustPut(t, s, "a", "content")
	_ = s.Close()

	reopened := mustReopen(t, dir)
	if !s.IsNew() || reopened.IsNew() {
		t.Errorf("IsNew: %v at first and %v later", s.IsNew(), reopened.IsNew())
	}
	object, err := reopened.Get(t.Context(), "a")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = object.Content.Close() }()
	if object.Record != want {
		t.Errorf("got %+v, want %+v", object.Record, want)
	}
	if want.Type != "text/plain" || time.Since(want.Modified) > time.Minute {
		t.Errorf("unexpected record: %+v", want)
	}
}

func TestConditions(t *testing.T) {
	s, _ := openTemp(t)
	old := mustPut(t, s, "replaced", "old").Hash
	current := mustPut(t, s, "replaced", "new").Hash
	mustPut(t, s, "deleted", "old")
	if err := s.Delete("deleted", Condition{}); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name      string
		object    string
		condition Condition
		holds     bool
	}{
		{"absent, never stored", "new", Condition{Absent: true}, true},
		{"absent, but there", "replaced", Condition{Absent: true}, false},
		{"absent, deleted", "deleted", Condition{Absent: true}, true},
		{"match", "replaced", Condition{Match: &current}, true},
		{"match of the previous content", "replaced", Condition{Match: &old}, false},
		{"match of a deleted object", "deleted", Condition{Match: &old}, false},
		{"match of nothing", "never", Condition{Match: &old}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before, err := read(s, tt.object)
			if err != nil {
				t.Fatal(err)
			}
			// An unread body shows that the condition is checked first
			body := io.Reader(strings.NewReader("new"))
			if !tt.holds {
				body = iotest.ErrReader(errors.New("the body was read"))
			}
			_, _, err = s.Put(PutRequest{Name: tt.object, Condition: tt.condition, Body: body})
			if tt.holds {
				if err != nil {
					t.Error(err)
				}
				return
			}
			for operation, err := range map[string]error{"put": err, "delete": s.Delete(tt.object, tt.condition)} {
				failed, ok := errors.AsType[*ConditionError](err)
				if !ok {
					t.Fatalf("%s: got %v, want a ConditionError", operation, err)
				}
				if exists := before != gone; exists != !failed.Current.Deleted || exists && failed.Current.Hash != current {
					t.Errorf("%s: wrong current record: %+v", operation, failed.Current)
				}
			}
			if after, _ := read(s, tt.object); after != before {
				t.Errorf("changed from %q to %q", before, after)
			}
		})
	}
}

func TestConditionIsCheckedAgainAfterReceiving(t *testing.T) {
	s, dir := openTemp(t)
	body := &callbackReader{Reader: strings.NewReader("slow"), callback: func() { mustPut(t, s, "a", "quick") }}
	_, _, err := s.Put(PutRequest{Name: "a", Condition: Condition{Absent: true}, Body: body})
	if _, ok := errors.AsType[*ConditionError](err); !ok {
		t.Errorf("got %v, want a ConditionError", err)
	}
	if got, _ := read(s, "a"); got != "quick" {
		t.Errorf("read %q", got)
	}
	if left := unfinished(t, dir); len(left) > 0 {
		t.Errorf("unfinished files: %q", left)
	}
}

type callbackReader struct {
	io.Reader
	callback func()
}

func (r *callbackReader) Read(p []byte) (int, error) {
	if r.callback != nil {
		r.callback()
		r.callback = nil
	}
	return r.Reader.Read(p)
}

func TestOnlyOneConcurrentCreationSucceeds(t *testing.T) {
	s, _ := openTemp(t)
	const writers = 40
	var group sync.WaitGroup
	errs := make([]error, writers)
	for i := range writers {
		group.Go(func() {
			_, _, errs[i] = s.Put(PutRequest{
				Name: "a", Condition: Condition{Absent: true}, Body: strings.NewReader(fmt.Sprint(i)),
			})
		})
	}
	group.Wait()

	winner := -1
	for i, err := range errs {
		if err == nil && winner >= 0 {
			t.Fatalf("both %d and %d succeeded", winner, i)
		}
		if err == nil {
			winner = i
		} else if _, ok := errors.AsType[*ConditionError](err); !ok {
			t.Errorf("writer %d: %v", i, err)
		}
	}
	if got, err := read(s, "a"); got != fmt.Sprint(winner) || err != nil {
		t.Errorf("writer %d succeeded, but read %q, %v", winner, got, err)
	}
}

func TestDeleteAndPutDoNotBothSucceed(t *testing.T) {
	s, _ := openTemp(t)
	for range 50 {
		hash := mustPut(t, s, "a", "old").Hash
		condition := Condition{Match: &hash}
		var group sync.WaitGroup
		var putErr, deleteErr error
		group.Go(func() {
			_, _, putErr = s.Put(PutRequest{Name: "a", Condition: condition, Body: strings.NewReader("new")})
		})
		group.Go(func() { deleteErr = s.Delete("a", condition) })
		group.Wait()
		if (putErr == nil) == (deleteErr == nil) {
			t.Fatalf("put: %v, delete: %v, want exactly one success", putErr, deleteErr)
		}
	}
}

func TestRefusedPutLeavesNothing(t *testing.T) {
	wrong := Hash{1}
	broken := errors.New("connection lost")
	tests := []struct {
		name    string
		request PutRequest
		want    error
	}{
		{"wrong hash", PutRequest{Name: "a", Hash: &wrong, Body: strings.NewReader("x")}, ErrHashMismatch},
		{"body breaks off", PutRequest{Name: "a", Body: io.MultiReader(strings.NewReader("x"), iotest.ErrReader(broken))}, broken},
		{"broken body is told apart", PutRequest{Name: "a", Body: iotest.ErrReader(broken)}, ErrBody},
		{"name", PutRequest{Name: "a//b", Body: strings.NewReader("x")}, ErrInvalidName},
		{"type with line break", PutRequest{Name: "a", Type: "text/plain\r\nX: y", Body: strings.NewReader("x")}, ErrInvalidType},
		{"long type", PutRequest{Name: "a", Type: strings.Repeat("x", 256), Body: strings.NewReader("x")}, ErrInvalidType},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, dir := openTemp(t)
			if _, _, err := s.Put(tt.request); !errors.Is(err, tt.want) {
				t.Errorf("got %v, want %v", err, tt.want)
			}
			if got, _ := read(s, "a"); got != gone {
				t.Errorf("read %q", got)
			}
			if left := unfinished(t, dir); len(left) > 0 {
				t.Errorf("unfinished files: %q", left)
			}
		})
	}
}

func TestPutRepairsDamagedContent(t *testing.T) {
	s, _ := openTemp(t)
	record := mustPut(t, s, "a", "content")
	if err := os.WriteFile(s.layout.blob(record.Hash), []byte("CONTENT"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustPut(t, s, "b", "content")
	if got, err := read(s, "a"); got != "content" || err != nil {
		t.Errorf("read %q, %v", got, err)
	}
}

func TestMissingContentIsNotAMissingObject(t *testing.T) {
	s, _ := openTemp(t)
	record := mustPut(t, s, "a", "content")
	if err := os.Remove(s.layout.blob(record.Hash)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(t.Context(), "a"); !errors.Is(err, ErrDamaged) || errors.Is(err, ErrNotFound) {
		t.Errorf("got %v, want ErrDamaged", err)
	}
}

func TestUnavailableContentIsNotDamaged(t *testing.T) {
	s, _ := openTemp(t)
	path := s.layout.blob(mustPut(t, s, "a", "content").Hash)
	// A link to itself fails like a lack of file descriptors: with another error
	// than a missing file
	if err := errors.Join(os.Remove(path), os.Symlink(path, path)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(t.Context(), "a"); err == nil || errors.Is(err, ErrDamaged) {
		t.Errorf("got %v, want an error other than ErrDamaged", err)
	}
}

func TestDamagedRecord(t *testing.T) {
	s, dir := openTemp(t)
	mustPut(t, s, "a", "content")
	mustPut(t, s, "b", "content")
	_ = s.Close()
	path := s.layout.record("a")
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	damages := map[string][]byte{"empty": nil, "cut off": original[:len(original)-1], "longer": append(original[:len(original):len(original)], '\n')}
	for i := range original {
		changed := append([]byte(nil), original...)
		changed[i] ^= 0x20 // Changes the case of letters, which JSON often ignores
		damages[fmt.Sprintf("byte %d", i)] = changed
	}
	other, err := os.ReadFile(s.layout.record("b"))
	if err != nil {
		t.Fatal(err)
	}
	damages["record of another name"] = other

	for name, data := range damages {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := readRecord(s.layout, path); err == nil {
			t.Errorf("%s: not noticed", name)
		}
	}

	s = mustReopen(t, dir)
	if err := s.Damage(); err == nil || !strings.Contains(err.Error(), path) {
		t.Errorf("Damage does not name the file: %v", err)
	}
	_, getErr := s.Get(t.Context(), "a")
	_, _, putErr := s.Put(PutRequest{Name: "a", Condition: Condition{Absent: true}, Body: strings.NewReader("x")})
	for operation, err := range map[string]error{"get": getErr, "put": putErr, "delete": s.Delete("a", Condition{})} {
		if !errors.Is(err, ErrDamaged) {
			t.Errorf("%s: got %v, want ErrDamaged", operation, err)
		}
	}
	if got, err := read(s, "b"); got != "content" || err != nil {
		t.Errorf("intact object: read %q, %v", got, err)
	}
}

func TestOnlyOneStorePerDirectory(t *testing.T) {
	s, dir := openTemp(t)
	if _, err := Open(dir); !errors.Is(err, ErrInUse) {
		t.Errorf("got %v, want ErrInUse", err)
	}
	mustPut(t, s, "a", "still works")
	_ = s.Close()
	mustReopen(t, dir)
}

func TestOpenDoesNotClearLinkedFolder(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprintf("existing store %v", existing), func(t *testing.T) {
			dir, elsewhere := t.TempDir(), t.TempDir()
			if existing {
				_ = mustReopen(t, dir).Close()
				if err := os.Remove(filepath.Join(dir, "tmp")); err != nil {
					t.Fatal(err)
				}
			}
			file := filepath.Join(elsewhere, "1")
			if err := errors.Join(os.WriteFile(file, nil, 0o600), os.Symlink(elsewhere, filepath.Join(dir, "tmp"))); err != nil {
				t.Fatal(err)
			}
			if s, err := open(dir, unsyncedDisk{}); err == nil {
				_ = s.Close()
				t.Error("not refused")
			}
			if _, err := os.Stat(file); err != nil {
				t.Errorf("a file outside of the data directory is gone: %v", err)
			}
		})
	}
}

func TestOpenRefuses(t *testing.T) {
	tests := []struct {
		name    string
		prepare func(dir string) error
		want    string
	}{
		{"missing directory", os.Remove, "does not exist"},
		{"foreign file", func(dir string) error {
			return os.WriteFile(filepath.Join(dir, "notes.txt"), nil, 0o600)
		}, "contains notes.txt"},
		{"foreign file in tmp", func(dir string) error {
			return errors.Join(os.Mkdir(filepath.Join(dir, "tmp"), 0o700),
				os.WriteFile(filepath.Join(dir, "tmp", "1"), []byte("my notes"), 0o600))
		}, "contains tmp/1"},
		{"small foreign file in tmp", func(dir string) error {
			return errors.Join(os.Mkdir(filepath.Join(dir, "tmp"), 0o700),
				os.WriteFile(filepath.Join(dir, "tmp", ".keep"), nil, 0o600))
		}, "contains tmp/.keep"},
		{"records without format", func(dir string) error {
			if err := os.MkdirAll(filepath.Join(dir, "names", "3f"), 0o700); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(dir, "names", "3f", "x"), nil, 0o600)
		}, "contains names/3f/x"},
		{"newer format", func(dir string) error {
			return os.WriteFile(filepath.Join(dir, "format"), []byte("2\n"), 0o600)
		}, `unknown format "2"`},
		{"missing folder", func(dir string) error {
			s, err := Open(dir)
			if err != nil {
				return err
			}
			_ = s.Close()
			return os.Remove(filepath.Join(dir, "names", "3f"))
		}, "names/3f"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := tt.prepare(dir); err != nil {
				t.Fatal(err)
			}
			if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("got %v, want an error with %q", err, tt.want)
			}
			if tt.name == "foreign file" {
				link := filepath.Join(t.TempDir(), "link")
				if err := os.Symlink(dir, link); err != nil {
					t.Fatal(err)
				}
				if _, err := Open(link); err == nil {
					t.Error("not refused through a symbolic link")
				}
				if _, err := os.Stat(filepath.Join(dir, "lock")); err == nil {
					t.Error("left a lock file in a foreign directory")
				}
			}
		})
	}
}
