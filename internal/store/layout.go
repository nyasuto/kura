package store

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Names in the data directory:
//
//	format      number of the format
//	lock        locked by the one process that uses the directory
//	blobs/ab/…  contents, each named after its own hash
//	names/3f/…  records, each named after the hash of the object's name
//	tmp/        unfinished files, removed at the next start
//
// All folders exist from the beginning. A missing one means damage.
const (
	formatName = "format"
	lockName   = "lock"
	blobsName  = "blobs"
	namesName  = "names"
	tmpName    = "tmp"

	currentFormat = "1\n"
)

type layout struct{ dir string }

func (l layout) format() string { return filepath.Join(l.dir, formatName) }
func (l layout) lock() string   { return filepath.Join(l.dir, lockName) }
func (l layout) tmp() string    { return filepath.Join(l.dir, tmpName) }

func (l layout) blob(hash Hash) string {
	return hashPath(filepath.Join(l.dir, blobsName), hash)
}

func (l layout) record(name string) string {
	return hashPath(filepath.Join(l.dir, namesName), nameHash(name))
}

func nameHash(name string) Hash { return sha256.Sum256([]byte(name)) }

func hashPath(parent string, hash Hash) string {
	text := hash.String()
	return filepath.Join(parent, text[:2], text)
}

// folders returns the folders that files are renamed into, in blobs or names.
func (l layout) folders(parent string) []string {
	folders := make([]string, 0, 256)
	for i := range 256 {
		folders = append(folders, filepath.Join(l.dir, parent, fmt.Sprintf("%02x", i)))
	}
	return folders
}

// inspect reports whether the directory still has to be initialized. It fails if
// the directory is neither new nor a store that this version can read, and
// changes nothing.
func (l layout) inspect() (isNew bool, err error) {
	info, err := os.Stat(l.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, fmt.Errorf("data directory does not exist: %s (create it first if this is a new store)", l.dir)
	}
	if err != nil {
		return false, fmt.Errorf("failed to check data directory: %w", err)
	}
	if !info.IsDir() {
		return false, fmt.Errorf("data directory is not a directory: %s", l.dir)
	}

	format, err := os.ReadFile(l.format())
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return true, l.checkNew()
	case err != nil:
		return false, fmt.Errorf("failed to read format: %w", err)
	case string(format) != currentFormat:
		return false, fmt.Errorf("unknown format %q in %s", strings.TrimSpace(string(format)), l.format())
	}
	return false, nil
}

// checkNew fails unless the directory without a format file is empty, or holds
// only what an interrupted initialization leaves behind.
func (l layout) checkNew() error {
	return filepath.WalkDir(l.dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("failed to look into data directory: %w", err)
		}
		relative, err := filepath.Rel(l.dir, path)
		if err != nil {
			return err
		}
		top, _, _ := strings.Cut(relative, string(filepath.Separator))
		switch {
		case relative == "lost+found": // The directory is a file system of its own
			return fs.SkipDir
		case relative == ".", relative == lockName, top == tmpName:
			return nil
		case (top == blobsName || top == namesName) && entry.IsDir():
			return nil
		}
		return fmt.Errorf("not a kura data directory: %s has no %s file, but contains %s", l.dir, formatName, relative)
	})
}

// initialize creates the folders and then the format file, which marks the
// directory as complete.
func (l layout) initialize(d disk) error {
	folders := []string{l.tmp(), filepath.Join(l.dir, blobsName), filepath.Join(l.dir, namesName)}
	folders = append(folders, l.folders(blobsName)...)
	folders = append(folders, l.folders(namesName)...)
	for _, folder := range folders {
		if err := d.mkdir(folder); err != nil && !errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("failed to create folder: %w", err)
		}
	}
	for _, folder := range []string{filepath.Join(l.dir, blobsName), filepath.Join(l.dir, namesName), l.dir} {
		if err := d.syncDir(folder); err != nil {
			return fmt.Errorf("failed to sync folder: %w", err)
		}
	}

	temp, err := writeTemp(d, l.tmp(), []byte(currentFormat))
	if err != nil {
		return fmt.Errorf("failed to write format: %w", err)
	}
	if err := d.rename(temp, l.format()); err != nil {
		return fmt.Errorf("failed to write format: %w", err)
	}
	if err := d.syncDir(l.dir); err != nil {
		return fmt.Errorf("failed to sync data directory: %w", err)
	}
	return nil
}

// clearTemp removes what was unfinished when the last process ended.
func (l layout) clearTemp(d disk) error {
	entries, err := os.ReadDir(l.tmp())
	if err != nil {
		return fmt.Errorf("failed to look for unfinished files: %w", err)
	}
	for _, entry := range entries {
		if err := d.remove(filepath.Join(l.tmp(), entry.Name())); err != nil {
			return fmt.Errorf("failed to remove unfinished file: %w", err)
		}
	}
	return nil
}

// syncFolders makes sure that all contents and records that are visible now
// survive a power cut. The last process may have ended between renaming a file
// and syncing its folder.
func (l layout) syncFolders(d disk) error {
	for _, folder := range append(l.folders(blobsName), l.folders(namesName)...) {
		if err := d.syncDir(folder); err != nil {
			return fmt.Errorf("failed to sync folder: %w", err)
		}
	}
	return nil
}

// writeTemp writes a synced file in dir and returns its path.
func writeTemp(d disk, dir string, data []byte) (path string, err error) {
	file, err := d.create(dir)
	if err != nil {
		return "", err
	}
	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = d.remove(file.Name()) // Best effort; the next start removes it too
		return "", err
	}
	return file.Name(), nil
}
