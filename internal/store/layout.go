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
	blobsName  = "blobs" // On the same file system as tmp, like names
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

// parseBlob returns the hash in the path of a content. It reports false for
// anything that the store does not make in blobs.
func (l layout) parseBlob(path string, entry fs.DirEntry) (Hash, bool) {
	hash, err := ParseHash(entry.Name())
	return hash, err == nil && l.blob(hash) == path && entry.Type().IsRegular()
}

// folders returns the folders that files are renamed into, in blobs or names.
func (l layout) folders(parent string) []string {
	folders := make([]string, 0, 256)
	for i := range 256 {
		folders = append(folders, filepath.Join(l.dir, parent, fmt.Sprintf("%02x", i)))
	}
	return folders
}

// walkFolders calls visit for each file in the folders until it returns an error.
// It calls failed for a folder that cannot be listed, and goes on if that returns
// nil.
func walkFolders(folders []string, visit func(path string, entry fs.DirEntry) error, failed func(error) error) error {
	for _, folder := range folders {
		entries, err := os.ReadDir(folder)
		if err != nil {
			if err := failed(fmt.Errorf("failed to list folder: %w", err)); err != nil {
				return err
			}
			continue
		}
		for _, entry := range entries {
			if err := visit(filepath.Join(folder, entry.Name()), entry); err != nil {
				return err
			}
		}
	}
	return nil
}

// resolveDir returns the path of the data directory without symbolic links.
func resolveDir(dir string) (string, error) {
	resolved, err := filepath.EvalSymlinks(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("data directory does not exist: %s (create it first if this is a new store)", dir)
	}
	if err != nil {
		return "", fmt.Errorf("failed to find data directory: %w", err)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("failed to check data directory: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("data directory is not a directory: %s", dir)
	}
	return resolved, nil
}

// inspect reports whether the directory still has to be initialized. It fails if
// the directory is neither new nor a store that this version can read, and
// changes nothing.
func (l layout) inspect() (isNew bool, err error) {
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
		case relative == ".", relative == lockName:
			return nil
		case (top == blobsName || top == namesName || relative == tmpName) && entry.IsDir():
			return nil
		case top == tmpName && isUnfinishedFormat(entry):
			return nil
		}
		return fmt.Errorf("not a kura data directory: %s has no %s file, but contains %s", l.dir, formatName, relative)
	})
}

// isUnfinishedFormat reports whether an entry of tmp can be the format file that
// initialize had not finished. It does not look at the content, which can be
// anything after a power cut.
func isUnfinishedFormat(entry fs.DirEntry) bool {
	info, err := entry.Info()
	return err == nil && info.Mode().IsRegular() && info.Size() <= int64(len(currentFormat)) &&
		strings.Trim(entry.Name(), "0123456789") == ""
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
	// The format file must not survive a power cut without the folders
	for _, folder := range []string{filepath.Join(l.dir, blobsName), filepath.Join(l.dir, namesName), l.dir} {
		if err := syncFolder(d, folder); err != nil {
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
	return nil // Durable after syncFolders
}

// clearTemp removes what was unfinished when the last process ended.
func (l layout) clearTemp(d disk) error {
	// The files behind a symbolic link would not be ours to remove
	if info, err := os.Lstat(l.tmp()); err != nil || !info.IsDir() {
		return fmt.Errorf("not a folder: %s", l.tmp())
	}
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

// syncFolders makes sure that the format file and all contents and records that
// are visible now survive a power cut. The last process may have ended between
// renaming a file and syncing its folder.
func (l layout) syncFolders(d disk) error {
	folders := append([]string{l.dir}, l.folders(blobsName)...)
	for _, folder := range append(folders, l.folders(namesName)...) {
		if err := syncFolder(d, folder); err != nil {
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
