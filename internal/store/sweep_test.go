package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
)

func mustSweep(t *testing.T, s *Store) Swept {
	t.Helper()
	swept, err := s.Sweep(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return swept
}

func mustDelete(t *testing.T, s *Store, name string) {
	t.Helper()
	if err := s.Delete(name, Condition{}); err != nil {
		t.Fatal(err)
	}
}

func TestSweepRemovesUnusedContents(t *testing.T) {
	s, _ := openTemp(t)
	mustPut(t, s, "replaced", "old")
	mustPut(t, s, "replaced", "new")
	mustPut(t, s, "deleted", "gone!")
	mustDelete(t, s, "deleted")
	mustPut(t, s, "shared", "shared")
	mustPut(t, s, "deleted too", "shared")
	mustDelete(t, s, "deleted too")
	mustPut(t, s, "empty", "")

	if got, want := mustSweep(t, s), (Swept{Contents: 2, Bytes: 8}); got != want {
		t.Errorf("removed %+v, want %+v", got, want)
	}
	if got := mustSweep(t, s); got != (Swept{}) {
		t.Errorf("then removed %+v", got)
	}
	checkState(t, s, state{"replaced": {"new"}, "shared": {"shared"}, "empty": {""}, "deleted": {gone}})
	if report, problems := check(t, s.Check); problems != "" || report.Unused != 0 || report.Contents != 3 {
		t.Errorf("got %+v with problems %q", report, problems)
	}
	mustPut(t, s, "deleted", "gone!")
	checkState(t, s, state{"deleted": {"gone!"}})
}

func TestSweepKeepsUnknownFiles(t *testing.T) {
	s, dir := openTemp(t)
	hash := mustPut(t, s, "a", "x").Hash
	mustDelete(t, s, "a")
	folder := filepath.Join(dir, blobsName, "00")
	unknown := []string{"unknown", hash.String(), strings.Repeat("0", 64)}
	for _, name := range unknown[:2] {
		if err := os.WriteFile(filepath.Join(folder, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(folder, unknown[2]), 0o700); err != nil {
		t.Fatal(err)
	}
	if got := mustSweep(t, s); got.Contents != 1 {
		t.Errorf("removed %+v", got)
	}
	if report, problems := check(t, s.Check); report.ContentProblems != len(unknown) || report.Unused != 0 {
		t.Errorf("got %+v with problems %q", report, problems)
	}
	for _, name := range unknown {
		if _, err := os.Lstat(filepath.Join(folder, name)); err != nil {
			t.Error(err)
		}
	}
}

func TestNothingIsSweptWhileRecordsAreDamaged(t *testing.T) {
	s, dir := openTemp(t)
	mustPut(t, s, "a", "x")
	mustPut(t, s, "b", "old")
	mustPut(t, s, "b", "new")
	record, err := os.ReadFile(s.layout.record("a"))
	if err != nil {
		t.Fatal(err)
	}
	expectRefusal := func(when string, s *Store) {
		t.Helper()
		before := snapshot(t, filepath.Join(dir, blobsName))
		if swept, err := s.Sweep(t.Context()); !errors.Is(err, ErrNotSwept) || swept != (Swept{}) {
			t.Errorf("%s: removed %+v, %v", when, swept, err)
		}
		if after := snapshot(t, filepath.Join(dir, blobsName)); len(after) != 1+256+3 || !maps.Equal(before, after) {
			t.Errorf("%s: %d entries are left", when, len(after))
		}
	}
	if err := os.WriteFile(s.layout.record("a"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	check(t, s.Check)
	expectRefusal("found by a check", s)
	_ = s.Close()
	s = mustReopen(t, dir)
	expectRefusal("found when opening", s)
	_ = s.Close()

	if err := os.WriteFile(s.layout.record("a"), record, 0o600); err != nil {
		t.Fatal(err)
	}
	s = mustReopen(t, dir)
	if got := mustSweep(t, s); got.Contents != 1 {
		t.Errorf("after the repair: removed %+v", got)
	}
	checkState(t, s, state{"a": {"x"}, "b": {"new"}})
}

func TestNothingIsSweptWithoutRecords(t *testing.T) {
	s, dir := openTemp(t)
	path := s.layout.record("a")
	mustPut(t, s, "a", "x")
	record, err := os.ReadFile(path)
	if err == nil {
		err = os.Remove(path)
	}
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	s = mustReopen(t, dir)
	if swept, err := s.Sweep(t.Context()); !errors.Is(err, ErrNotSwept) {
		t.Errorf("without any record: removed %+v, %v", swept, err)
	}

	mustPut(t, s, "b", "y")
	if err := os.WriteFile(path, record, 0o600); err != nil { // Too late to be in memory
		t.Fatal(err)
	}
	if _, problems := check(t, s.Check); !strings.Contains(problems, "was not there when the store was opened") {
		t.Errorf("got problems %q", problems)
	}
	if swept, err := s.Sweep(t.Context()); !errors.Is(err, ErrNotSwept) {
		t.Errorf("with a restored record: removed %+v, %v", swept, err)
	}
	_ = s.Close()
	s = mustReopen(t, dir)
	mustSweep(t, s)
	checkState(t, s, state{"a": {"x"}, "b": {"y"}})
}

func TestNothingIsSweptWithoutFolders(t *testing.T) {
	s, dir := openTemp(t)
	mustPut(t, s, "a", "x")
	mustPut(t, s, "b", "x")
	mustPut(t, s, "b", "y")
	_ = s.Close()
	if err := os.RemoveAll(filepath.Dir(s.layout.record("a"))); err != nil {
		t.Fatal(err)
	}
	index, err := loadIndex(layout{dir}, func(error) error { return nil }) // As for a check
	if err != nil {
		t.Fatal(err)
	}
	if swept, err := newStore(layout{dir}, osDisk{}, index).Sweep(t.Context()); !errors.Is(err, ErrNotSwept) {
		t.Errorf("removed %+v, %v", swept, err)
	}
}

func TestSweepGoesOnAfterFailures(t *testing.T) {
	d := newCrashDisk(t.TempDir())
	s := mustOpen(t, d)
	for i := range 10 {
		mustPut(t, s, "a", fmt.Sprint(i))
	}
	failed := false
	d.fail = func(int) error {
		if failed {
			return nil
		}
		failed = true
		return syscall.EIO
	}
	if swept, err := s.Sweep(t.Context()); !errors.Is(err, syscall.EIO) || swept.Contents != 8 {
		t.Errorf("removed %+v, %v", swept, err)
	}
	if swept := mustSweep(t, s); swept.Contents != 1 {
		t.Errorf("then removed %+v", swept)
	}
}

func TestSweptContentIsNotNotedAsDamaged(t *testing.T) {
	s, _ := openTemp(t)
	old := mustPut(t, s, "a", "old")
	mustPut(t, s, "a", "new")
	mustSweep(t, s)
	if _, err := s.openContent(t.Context(), old); !errors.Is(err, ErrDamaged) { // As a slow reader does
		t.Errorf("got %v", err)
	}
	damaged := mustPut(t, s, "b", "b")
	damageBlob(t, s, damaged.Hash, damages["first byte"])
	if _, err := read(s, "b"); !errors.Is(err, ErrDamaged) {
		t.Errorf("got %v", err)
	}
	mustDelete(t, s, "b")
	if noted := len(s.index.damagedContents); noted > 0 {
		t.Errorf("%d damaged contents are noted that nobody uses", noted)
	}
}

func TestNothingIsSweptAfterFailure(t *testing.T) {
	d := newCrashDisk(t.TempDir())
	s := mustOpen(t, d)
	mustPut(t, s, "a", "old")
	mustPut(t, s, "a", "new")
	// Now the store does not know whether "a" stands for "new" or "newer"
	d.fail = func(step int) error {
		if d.steps[step] == "sync folder "+namesName {
			return syscall.EIO
		}
		return nil
	}
	if _, _, err := s.Put(PutRequest{Name: "a", Body: strings.NewReader("newer")}); !errors.Is(err, ErrFailed) {
		t.Fatalf("got %v", err)
	}
	if swept, err := s.Sweep(t.Context()); !errors.Is(err, ErrFailed) || swept != (Swept{}) {
		t.Errorf("removed %+v, %v", swept, err)
	}
}

func TestSweepEndsWithTheContext(t *testing.T) {
	s, _ := openTemp(t)
	for i := range 10 {
		mustPut(t, s, "a", fmt.Sprint(i))
	}
	swept, err := s.Sweep(&endingContext{t.Context(), 4})
	if !errors.Is(err, context.Canceled) || swept.Contents < 3 || swept.Contents > 4 { // One is used
		t.Errorf("removed %+v, %v", swept, err)
	}
}

func TestReadingGoesOnAfterSweep(t *testing.T) {
	s, _ := openTemp(t)
	content := strings.Repeat("x", 100_000)
	mustPut(t, s, "a", content)
	object, err := s.Get(t.Context(), "a")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = object.Content.Close() }()
	mustDelete(t, s, "a")
	if swept := mustSweep(t, s); swept.Contents != 1 {
		t.Fatalf("removed %+v", swept)
	}
	if got, err := io.ReadAll(object.Content); string(got) != content || err != nil {
		t.Errorf("read %d bytes, %v", len(got), err)
	}
}

// Few names and contents, so that a content is often swept just when it is stored
// or read again.
func TestSweepWhileContentsAreStoredAgain(t *testing.T) {
	s, _ := openTemp(t)
	const changes, names, contents = 3000, 4, 3
	var changed atomic.Int64
	var group sync.WaitGroup
	during := func(do func() error) {
		group.Go(func() {
			for changed.Load() < changes && !t.Failed() {
				if err := do(); err != nil {
					t.Error(err)
				}
			}
		})
	}
	for writer := range 4 {
		i := writer
		during(func() error {
			defer changed.Add(1)
			i += 5
			name := fmt.Sprint(i % names)
			if i%2 == 0 {
				return s.Delete(name, Condition{})
			}
			record, _, err := s.Put(PutRequest{Name: name, Body: strings.NewReader(strings.Repeat("x", i%contents))})
			if err == nil && record.Size != int64(i%contents) {
				err = fmt.Errorf("stored %+v", record)
			}
			return err
		})
	}
	during(func() error { _, err := read(s, "1"); return err })
	during(func() error { _, err := read(s, "3"); return err })
	var swept atomic.Int64
	during(func() error {
		result, err := s.Sweep(t.Context())
		swept.Add(int64(result.Contents))
		return err
	})
	during(func() error {
		_, err := s.Check(t.Context(), func(problem string) { t.Errorf("the check found %q", problem) })
		return err
	})
	group.Wait()

	t.Logf("%d contents were swept", swept.Load())
	if swept.Load() < 20 {
		t.Errorf("only %d contents were swept", swept.Load())
	}
	mustSweep(t, s)
	if report, problems := check(t, s.Check); problems != "" || report.Unused != 0 {
		t.Errorf("got %+v with problems %q", report, problems)
	}
}
