package store

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

var errCrashed = errors.New("the process has ended")

// crashDisk is a real directory that can fail or stop at any step, and that
// tracks what would be left of it after a power cut. What is there right after
// the process is killed is in the directory itself.
//
// It assumes the least that POSIX allows: the content of a file is lost unless
// the file was synced, and changes to a folder may or may not survive until the
// folder is synced. But it does not try that only some of the unsynced changes to
// one folder survive. That matters if more than one change is made before a sync,
// which only happens during initialization, and when contents are removed, which do
// not depend on each other.
type crashDisk struct {
	real osDisk
	root string

	steps   []string             // Every operation so far
	fail    func(step int) error // Called before each operation; an error makes it fail
	folders map[string]*folderState
}

type folderState struct {
	now, synced map[string]*fileState // By file name; nil stands for a folder
}

type fileState struct{ now, synced []byte }

func newCrashDisk(root string) *crashDisk {
	d := &crashDisk{root: root, fail: func(int) error { return nil }, folders: make(map[string]*folderState)}
	d.folder(root)
	return d
}

func (d *crashDisk) folder(path string) *folderState {
	if d.folders[path] == nil {
		d.folders[path] = &folderState{now: make(map[string]*fileState), synced: make(map[string]*fileState)}
	}
	return d.folders[path]
}

func (d *crashDisk) step(operation, path string) error {
	relative, err := filepath.Rel(d.root, path)
	if err != nil {
		return err
	}
	top, _, _ := strings.Cut(relative, string(filepath.Separator))
	d.steps = append(d.steps, operation+" "+top)
	return d.fail(len(d.steps) - 1)
}

// crashAt makes the operation number step and all later ones fail.
func (d *crashDisk) crashAt(step int) {
	d.fail = func(current int) error {
		if current >= step {
			return errCrashed
		}
		return nil
	}
}

func (d *crashDisk) create(dir string) (diskFile, error) {
	if err := d.step("create", dir); err != nil {
		return nil, err
	}
	file, err := d.real.create(dir)
	if err != nil {
		return nil, err
	}
	state := &fileState{}
	d.folder(dir).now[filepath.Base(file.Name())] = state
	return &crashFile{diskFile: file, disk: d, state: state}, nil
}

func (d *crashDisk) mkdir(path string) error {
	if err := d.step("mkdir", path); err != nil {
		return err
	}
	if err := d.real.mkdir(path); err != nil {
		return err
	}
	d.folder(path)
	d.folder(filepath.Dir(path)).now[filepath.Base(path)] = nil
	return nil
}

func (d *crashDisk) rename(from, to string) error {
	if err := d.step("rename", to); err != nil {
		return err
	}
	if err := d.real.rename(from, to); err != nil {
		return err
	}
	source := d.folder(filepath.Dir(from)).now
	d.folder(filepath.Dir(to)).now[filepath.Base(to)] = source[filepath.Base(from)]
	delete(source, filepath.Base(from))
	return nil
}

func (d *crashDisk) remove(path string) error {
	if err := d.step("remove", path); err != nil {
		return err
	}
	if err := d.real.remove(path); err != nil {
		return err
	}
	delete(d.folder(filepath.Dir(path)).now, filepath.Base(path))
	return nil
}

func (d *crashDisk) openFolder(path string) (diskFolder, error) {
	if err := d.step("open folder", path); err != nil {
		return nil, err
	}
	folder, err := d.real.openFolder(path)
	if err != nil {
		return nil, err
	}
	return &crashFolder{diskFolder: folder, disk: d, path: path}, nil
}

type crashFolder struct {
	diskFolder
	disk *crashDisk
	path string
}

func (f *crashFolder) Sync() error {
	if err := f.disk.step("sync folder", f.path); err != nil {
		return err
	}
	state := f.disk.folder(f.path)
	state.synced = maps.Clone(state.now)
	return nil
}

type crashFile struct {
	diskFile
	disk  *crashDisk
	state *fileState
}

func (f *crashFile) Write(p []byte) (int, error) {
	if err := f.disk.step("write", f.Name()); err != nil {
		return 0, err
	}
	f.state.now = append(f.state.now, p...)
	return f.diskFile.Write(p)
}

func (f *crashFile) Sync() error {
	if err := f.disk.step("sync file", f.Name()); err != nil {
		return err
	}
	f.state.synced = slices.Clone(f.state.now)
	return nil
}

// powerCuts returns directories with what may be left after a power cut now. In
// each, the unsynced changes to a different choice of folders have survived.
func (d *crashDisk) powerCuts(t *testing.T) map[string]string {
	t.Helper()
	results := make(map[string]string)
	var seen []map[string]string
	for _, survived := range [][]string{nil, {blobsName}, {namesName}, {blobsName, namesName, "."}} {
		left := make(map[string]string)
		d.collect(".", survived, left)
		if slices.ContainsFunc(seen, func(other map[string]string) bool { return maps.Equal(left, other) }) {
			continue
		}
		seen = append(seen, left)

		dir := t.TempDir()
		for _, path := range slices.Sorted(maps.Keys(left)) { // Folders before their contents
			var err error
			if folder, ok := strings.CutSuffix(path, "/"); ok {
				err = os.Mkdir(filepath.Join(dir, folder), 0o700)
			} else {
				err = os.WriteFile(filepath.Join(dir, path), []byte(left[path]), 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		results[fmt.Sprintf("power cut, unsynced changes to %q survive", survived)] = dir
	}
	return results
}

// collect adds what is left in folder to left: contents by path, and folders as
// paths with a slash at the end.
func (d *crashDisk) collect(folder string, survived []string, left map[string]string) {
	state := d.folder(filepath.Join(d.root, folder))
	entries := state.synced
	top, _, _ := strings.Cut(folder, "/")
	if slices.Contains(survived, top) {
		entries = state.now
	}
	for name, file := range entries {
		path := filepath.Join(folder, name)
		if file != nil {
			left[path] = string(file.synced)
			continue
		}
		left[path+"/"] = ""
		d.collect(path, survived, left)
	}
}
