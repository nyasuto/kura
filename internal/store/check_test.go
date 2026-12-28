package store

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

type checkFunc func(context.Context, func(string)) (Report, error)

func check(t *testing.T, run checkFunc) (Report, string) {
	t.Helper()
	var problems []string
	report, err := run(t.Context(), func(problem string) { problems = append(problems, problem) })
	if err != nil {
		t.Fatal(err)
	}
	if report.Problems() != len(problems) {
		t.Errorf("counted %d problems, but told about %q", report.Problems(), problems)
	}
	return report, strings.Join(problems, "\n")
}

func inDir(dir string) checkFunc {
	return func(ctx context.Context, problem func(string)) (Report, error) { return CheckDir(ctx, dir, problem) }
}

func TestCheckOfHealthyStore(t *testing.T) {
	s, dir := openTemp(t)
	mustPut(t, s, "a", "old")
	mustPut(t, s, "a", "shared")
	mustPut(t, s, "b", "shared")
	mustPut(t, s, "c", "")
	mustPut(t, s, "gone", "gone!")
	if err := s.Delete("gone", Condition{}); err != nil {
		t.Fatal(err)
	}
	want := Report{Records: 4, Contents: 2, ContentBytes: 6, Unused: 2, UnusedBytes: 8}
	compare := func(run checkFunc) {
		t.Helper()
		got, problems := check(t, run)
		if got.Finished.Before(got.Started) || got.Started.IsZero() {
			t.Errorf("checked from %v to %v", got.Started, got.Finished)
		}
		got.Started, got.Finished = want.Started, want.Finished
		if got != want || problems != "" {
			t.Errorf("got %+v with problems %q, want %+v", got, problems, want)
		}
	}
	compare(s.Check)
	if _, err := CheckDir(t.Context(), dir, nil); !errors.Is(err, ErrInUse) {
		t.Errorf("while the store is open: %v", err)
	}
	_ = s.Close()
	before := snapshot(t, dir)
	compare(inDir(dir))
	if after := snapshot(t, dir); !maps.Equal(before, after) {
		t.Errorf("the check changed %v to %v", before, after)
	}
}

// snapshot returns the size and time of all files in dir.
func snapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := make(map[string]string)
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err == nil {
			files[path] = fmt.Sprint(info.Mode(), info.Size(), info.ModTime())
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestCheckRefusesDirectoriesWithoutStore(t *testing.T) {
	empty := t.TempDir()
	for _, dir := range []string{empty, filepath.Join(empty, "missing")} {
		if _, err := CheckDir(t.Context(), dir, nil); err == nil {
			t.Errorf("no error for %s", dir)
		}
	}
	if files := snapshot(t, empty); len(files) != 1 {
		t.Errorf("the check left %v", files)
	}
}

func TestCheckFindsEveryChange(t *testing.T) {
	const content = "content"
	at := func(position int) func([]byte) []byte {
		return func(data []byte) []byte { data[position] ^= 1; return data }
	}
	type change struct {
		name    string
		path    func(*Store, Record) string
		change  func([]byte) []byte // Nil to remove the file
		want    string
		offline bool // Whether it can be found without the records in memory
	}
	blob := func(s *Store, r Record) string { return s.layout.blob(r.Hash) }
	record := func(s *Store, r Record) string { return s.layout.record(r.Name) }
	changes := []change{
		{"no content", blob, nil, `object "a": `, true},
		{"cut content", blob, func([]byte) []byte { return nil }, `object "a": `, true},
		{"no record", record, nil, "failed to read record", false},
		{"cut record", record, func([]byte) []byte { return nil }, "damaged record", true},
	}
	for i := range content {
		changes = append(changes, change{fmt.Sprint("content byte ", i), blob, at(i), `object "a": `, true})
	}
	size := 0
	{
		s, _ := openTemp(t)
		data, err := os.ReadFile(record(s, mustPut(t, s, "a", content)))
		if err != nil {
			t.Fatal(err)
		}
		size = len(data) - 2 // The time may be shorter in another record
	}
	for i := 0; i < size; i += 5 {
		changes = append(changes, change{fmt.Sprint("record byte ", i), record, at(i), "damaged record", true})
	}

	for _, tt := range changes {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s, dir := openTemp(t)
			stored := mustPut(t, s, "a", content)
			mustPut(t, s, "b", "other")
			path := tt.path(s, stored)
			if tt.change == nil {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			} else {
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, tt.change(data), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if report, problems := check(t, s.Check); report.Problems() != 1 || !strings.Contains(problems, tt.want) {
				t.Errorf("running: got problems %q", problems)
			}
			_ = s.Close()
			report, problems := check(t, inDir(dir))
			if !tt.offline {
				if report.Problems() != 0 || report.Unused != 1 {
					t.Errorf("stopped: got %+v with problems %q", report, problems)
				}
			} else if report.Problems() != 1 || !strings.Contains(problems, tt.want) {
				t.Errorf("stopped: got problems %q", problems)
			}
		})
	}
}

func TestCheckFindsMisplacedFiles(t *testing.T) {
	s, dir := openTemp(t)
	a, b := mustPut(t, s, "a", "1"), mustPut(t, s, "b", "2")
	_ = s.Close()
	copyFile := func(from, to string) {
		data, err := os.ReadFile(from)
		if err == nil {
			err = os.WriteFile(to, data, 0o600)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	copyFile(s.layout.record("a"), s.layout.record("b"))
	copyFile(s.layout.blob(a.Hash), filepath.Join(filepath.Dir(s.layout.blob(b.Hash)), "copy"))
	copyFile(s.layout.blob(a.Hash), filepath.Join(filepath.Dir(s.layout.blob(b.Hash)), a.Hash.String()))
	report, problems := check(t, inDir(dir))
	if report.RecordProblems != 1 || report.ContentProblems != 2 ||
		!strings.Contains(problems, "belongs to another name") || strings.Count(problems, "unknown file") != 2 {
		t.Errorf("got problems %q", problems)
	}
}

func TestCheckFindsOldRecords(t *testing.T) {
	s, _ := openTemp(t)
	mustPut(t, s, "a", "1")
	old, err := os.ReadFile(s.layout.record("a"))
	if err != nil {
		t.Fatal(err)
	}
	mustPut(t, s, "a", "2")
	if err := os.WriteFile(s.layout.record("a"), old, 0o600); err != nil { // As after a wrong restore
		t.Fatal(err)
	}
	if _, problems := check(t, s.Check); !strings.Contains(problems, `record of "a" is not the one that was written last`) {
		t.Errorf("got problems %q", problems)
	}
}

func TestCheckGoesOnAfterProblems(t *testing.T) {
	s, _ := openTemp(t)
	// Many of them, because the order is random
	for i := range 10 {
		record := mustPut(t, s, fmt.Sprint("shared ", i), "shared")
		if i == 0 {
			damageBlob(t, s, record.Hash, damages["first byte"])
		}
	}
	for i := range 10 {
		path := s.layout.blob(mustPut(t, s, fmt.Sprint("loop ", i), fmt.Sprint(i)).Hash)
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(path, path); err != nil { // Fails to open, even for root
			t.Fatal(err)
		}
	}
	// The last put of shared has repaired it
	damageBlob(t, s, s.index.records["shared 0"].Hash, damages["first byte"])
	if report, problems := check(t, s.Check); report.ContentProblems != 20 {
		t.Errorf("got problems %q", problems)
	}
}

func TestCheckWhileObjectsChange(t *testing.T) {
	s, _ := openTemp(t)
	const changes = 1500
	var changed atomic.Int64
	var group sync.WaitGroup
	for writer := range 4 {
		group.Go(func() {
			for i := writer; changed.Add(1) <= changes; i += 5 {
				name := fmt.Sprint(i % 20)
				_, _, err := s.Put(PutRequest{Name: name, Body: strings.NewReader(fmt.Sprint(i % 7))})
				if err == nil && i%3 == 0 {
					err = s.Delete(name, Condition{})
				}
				if err != nil {
					t.Errorf("failed to change %s: %v", name, err)
					return
				}
			}
		})
	}
	rounds := 0
	for ; changed.Load() < changes && !t.Failed(); rounds++ {
		if _, problems := check(t, s.Check); problems != "" {
			t.Errorf("found %q", problems)
		}
	}
	group.Wait()
	t.Logf("%d checks", rounds)
	if rounds < 3 {
		t.Errorf("only %d checks", rounds)
	}
}

func TestCheckDoesNotHoldUpOthers(t *testing.T) {
	s, _ := openTemp(t)
	damageBlob(t, s, mustPut(t, s, "damaged", "x").Hash, damages["empty"])
	if err := os.Remove(s.layout.record("damaged")); err != nil {
		t.Fatal(err)
	}
	calls := 0
	_, err := s.Check(t.Context(), func(string) { // Would never return if the check held a lock
		calls++
		mustPut(t, s, "a", "y")
		if got, err := read(s, "a"); got != "y" || err != nil {
			t.Errorf("read %q, %v", got, err)
		}
	})
	if err != nil || calls != 2 {
		t.Errorf("%d problems, %v", calls, err)
	}
}

func TestCheckEndsWithTheContext(t *testing.T) {
	s, _ := openTemp(t)
	mustPut(t, s, "a", "x")
	for looks := 0; ; looks++ { // End it at every point
		ctx := &endingContext{t.Context(), looks}
		_, err := s.Check(ctx, func(problem string) { t.Errorf("after %d looks: %s", looks, problem) })
		if err == nil {
			if looks < 5 {
				t.Errorf("only %d looks at the context", looks)
			}
			return
		}
		if !errors.Is(err, context.Canceled) {
			t.Errorf("after %d looks: %v", looks, err)
		}
		if status, err := s.Status(); err != nil || status.LastCheck != nil || status.Damaged != 0 {
			t.Fatalf("after %d looks: %+v, %v", looks, status, err)
		}
	}
}

func TestStatus(t *testing.T) {
	s, dir := openTemp(t)
	expect := func(when string, s *Store, want Status) {
		t.Helper()
		got, err := s.Status()
		got.LastCheck = nil
		if err != nil || got != want {
			t.Errorf("%s: got %+v, %v, want %+v", when, got, err, want)
		}
	}
	expect("empty", s, Status{})
	mustPut(t, s, "a", "12345")
	mustPut(t, s, "b", "12345")
	shared := mustPut(t, s, "c", "12345")
	mustPut(t, s, "c", "123")
	mustPut(t, s, "d", "1234")
	mustPut(t, s, "e", "")
	want := Status{Objects: 5, Bytes: 17, Contents: 4, ContentBytes: 12}
	expect("after changes", s, want)
	if err := s.Delete("d", Condition{}); err != nil {
		t.Fatal(err)
	}
	want = Status{Objects: 4, Bytes: 13, Deleted: 1, Contents: 3, ContentBytes: 8}
	expect("after a deletion", s, want)

	path := s.layout.blob(shared.Hash)
	healthy, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	damageBlob(t, s, shared.Hash, damages["first byte"])
	check(t, s.Check)
	want.Damaged = 2
	expect("with a damaged content", s, want)
	if status, _ := s.Status(); status.LastCheck == nil || status.LastCheck.Problems() != 2 {
		t.Errorf("last check is %+v", status.LastCheck)
	}
	if err := os.WriteFile(path, healthy, 0o600); err != nil {
		t.Fatal(err)
	}
	check(t, s.Check)
	want.Damaged = 0
	expect("after a repair by hand", s, want)
	_ = s.Close()
	expect("reopened", mustReopen(t, dir), want)
}
