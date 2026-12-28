package store

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

const (
	gone  = "(no object)" // As a content: there is no object
	sweep = "(sweep)"     // As a name: remove unused contents
)

type change struct {
	name    string
	content string // Or gone, to delete the object
}

// changes covers a new object, a replaced one, a deleted one, one that comes back
// two that share their content, and one whose content was swept before.
var changes = []change{
	{"a", "first"},
	{"b", "other"},
	{"a", "second"},
	{sweep, ""},
	{"c", "second"},
	{"b", gone},
	{"b", "third"},
	{"a", gone},
	{sweep, ""},
	{"b", "other"},
}

// state is what may be found under each name. Two contents mean that a change was
// under way.
type state map[string][]string

// apply makes the changes until the store fails and returns what may be found
// afterwards.
func apply(t *testing.T, s *Store, changes []change) state {
	t.Helper()
	expected := state{"a": {gone}, "b": {gone}, "c": {gone}}
	for _, change := range changes {
		var err error
		if change.name == sweep {
			if _, err := s.Sweep(t.Context()); errors.Is(err, ErrFailed) || errors.Is(err, errCrashed) {
				return expected
			}
			continue
		}
		if change.content == gone {
			err = s.Delete(change.name, Condition{})
		} else {
			_, _, err = s.Put(PutRequest{Name: change.name, Body: strings.NewReader(change.content)})
		}
		switch {
		case err == nil:
			expected[change.name] = []string{change.content}
		case errors.Is(err, ErrFailed):
			expected[change.name] = append(expected[change.name], change.content)
			return expected
		case errors.Is(err, errCrashed): // Before anything could be visible
			return expected
		}
		// Any other error promises that nothing has changed
	}
	return expected
}

// checkState compares the store with what may be found in it, and returns what
// is there.
func checkState(t *testing.T, s *Store, expected state) state {
	t.Helper()
	if err := s.Damage(); err != nil {
		t.Errorf("damage: %v", err)
	}
	found := make(state)
	for name, allowed := range expected {
		got, err := read(s, name)
		if err != nil {
			t.Errorf("%s: %v", name, err)
		} else if !slices.Contains(allowed, got) {
			t.Errorf("%s: got %q, want one of %q", name, got, allowed)
		}
		found[name] = []string{got}
	}
	return found
}

func read(s *Store, name string) (string, error) {
	object, err := s.Get(context.Background(), name)
	if errors.Is(err, ErrNotFound) {
		return gone, nil
	}
	if err != nil {
		return "", err
	}
	defer func() { _ = object.Content.Close() }()
	content, err := io.ReadAll(object.Content)
	return string(content), err
}

// unsyncedDisk saves time where only the visible state matters.
type unsyncedDisk struct{ osDisk }

func (unsyncedDisk) openFolder(string) (diskFolder, error) { return unsyncedFolder{}, nil }

type unsyncedFolder struct{ io.Closer }

func (unsyncedFolder) Sync() error  { return nil }
func (unsyncedFolder) Close() error { return nil }

func checkPowerCuts(t *testing.T, d *crashDisk, expected state) {
	t.Helper()
	for name, dir := range d.powerCuts(t) {
		s, err := open(dir, unsyncedDisk{})
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		found := checkState(t, s, expected)
		mustPut(t, s, "new", "new")
		if _, err := s.Sweep(t.Context()); err != nil { // Must not remove what is left of the changes
			t.Error(err)
		}
		checkState(t, s, found)
		if report, problems := check(t, s.Check); report.Unused != 0 || problems != "" {
			t.Errorf("after sweeping: got %+v with problems %q", report, problems)
		}
		_ = s.Close()
		if t.Failed() {
			t.Fatal(name)
		}
	}
}

// forEachStep calls test once for every disk operation of the changes, with a new
// store and the number of that operation.
func forEachStep(t *testing.T, test func(t *testing.T, d *crashDisk, s *Store, step int)) {
	d := newCrashDisk(t.TempDir())
	s := mustOpen(t, d)
	opened := len(d.steps)
	apply(t, s, changes)
	steps := d.steps[opened:]
	if len(steps) < 6*len(changes) { // A record alone takes 6
		t.Fatalf("suspiciously few steps: %q", steps)
	}

	for i, name := range steps {
		t.Run(strings.ReplaceAll(name, " ", "_"), func(t *testing.T) {
			t.Parallel()
			d := newCrashDisk(t.TempDir())
			test(t, d, mustOpen(t, d), opened+i)
		})
	}
}

func mustOpen(t *testing.T, d disk) *Store {
	t.Helper()
	dir := t.TempDir()
	if crash, ok := d.(*crashDisk); ok {
		dir = crash.root
	}
	s, err := open(dir, d)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestCrashAtEveryStep(t *testing.T) {
	forEachStep(t, func(t *testing.T, d *crashDisk, s *Store, step int) {
		d.crashAt(step)
		expected := apply(t, s, changes)
		_ = s.Close()

		checkPowerCuts(t, d, expected)

		// Killed, but still under power: all unsynced changes are visible
		d.fail = func(int) error { return nil }
		s = mustOpen(t, d)
		found := checkState(t, s, expected)
		// What was read once must not disappear in a power cut after that
		checkPowerCuts(t, d, found)
		if left := unfinished(t, d.root); len(left) > 0 {
			t.Errorf("unfinished files after the start: %q", left)
		}
	})
}

func TestFailureAtEveryStep(t *testing.T) {
	for _, cause := range []error{syscall.EIO, syscall.ENOSPC} {
		t.Run(cause.Error(), func(t *testing.T) {
			forEachStep(t, func(t *testing.T, d *crashDisk, s *Store, step int) {
				d.fail = func(current int) error {
					if current == step {
						return cause
					}
					return nil
				}
				expected := apply(t, s, changes)
				checkPowerCuts(t, d, expected)

				operation := d.steps[step]
				uncertain := strings.HasPrefix(operation, "sync folder") ||
					strings.HasPrefix(operation, "rename") && !errors.Is(cause, syscall.ENOSPC)
				if uncertain {
					if _, err := s.Get(t.Context(), "a"); !errors.Is(err, ErrFailed) {
						t.Errorf("the store goes on after a failed %q: %v", operation, err)
					}
					if _, err := s.List("", "", 1); !errors.Is(err, ErrFailed) {
						t.Errorf("the store still lists objects after a failed %q: %v", operation, err)
					}
					if _, err := s.Status(); !errors.Is(err, ErrFailed) {
						t.Errorf("the store still has a status after a failed %q: %v", operation, err)
					}
					select {
					case <-s.Failed():
					default:
						t.Error("Failed is not closed")
					}
					return
				}
				checkState(t, s, expected)
				if left := unfinished(t, d.root); len(left) > 0 {
					t.Errorf("unfinished files after a failed %q: %q", operation, left)
				}
			})
		})
	}
}

func TestFullDiskIsReported(t *testing.T) {
	d := newCrashDisk(t.TempDir())
	s := mustOpen(t, d)
	d.fail = func(int) error { return syscall.ENOSPC }
	_, _, err := s.Put(PutRequest{Name: "a", Body: strings.NewReader("x")})
	if !errors.Is(err, ErrNoSpace) {
		t.Errorf("got %v, want ErrNoSpace", err)
	}
}

func unfinished(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dir, tmpName))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func TestCrashWhileInitializing(t *testing.T) {
	d := newCrashDisk(t.TempDir())
	_ = mustOpen(t, d).Close()

	total, seen := make(map[string]int), make(map[string]int)
	for _, name := range d.steps {
		total[name]++
	}
	for step, name := range d.steps {
		// The 512 folders are treated alike, so look at the first and last ones only
		if seen[name]++; seen[name] > 3 && seen[name] < total[name]-1 {
			continue
		}
		t.Run(strings.ReplaceAll(name, " ", "_"), func(t *testing.T) {
			t.Parallel()
			d := newCrashDisk(t.TempDir())
			d.crashAt(step)
			if s, err := open(d.root, d); err == nil {
				_ = s.Close()
				t.Fatal("opened in spite of a crash")
			}
			checkPowerCuts(t, d, nil)
			d.fail = func(int) error { return nil }
			checkPowerCuts(t, d, apply(t, mustOpen(t, d), changes[:1]))
		})
	}
}

func TestOpenFailsIfFoldersCannotBeSynced(t *testing.T) {
	d := newCrashDisk(t.TempDir())
	_ = mustOpen(t, d).Close()
	first := len(d.steps)
	_ = mustOpen(t, d).Close()
	steps := d.steps[first:]
	if len(steps) != 2*513 {
		t.Fatalf("opening an existing store takes %d steps, want two for each folder", len(steps))
	}
	for _, step := range []int{1, 3, 511, 513, 515, 1025} {
		start := len(d.steps)
		d.fail = func(current int) error {
			if current == start+step {
				return syscall.EIO
			}
			return nil
		}
		if s, err := open(d.root, d); !errors.Is(err, syscall.EIO) {
			t.Errorf("folder %d: got %v, want EIO", step, err)
			if s != nil {
				_ = s.Close()
			}
		}
	}
}
