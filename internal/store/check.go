package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// Report is the result of a check.
type Report struct {
	Started, Finished time.Time

	Records      int   // Number of records, including those of deleted objects
	Contents     int   // Number of contents that belong to objects
	ContentBytes int64 // Their size

	RecordProblems  int // Damaged, missing and unknown records
	ContentProblems int // Objects with a damaged or missing content, and unknown files

	// Contents that belong to no object. That is no problem: they stay behind when
	// an object is replaced or deleted, or when a change is interrupted.
	Unused      int
	UnusedBytes int64
}

// Problems returns the number of all problems.
func (r Report) Problems() int { return r.RecordProblems + r.ContentProblems }

// CheckDir checks the store in dir, which no other process may have open. It
// changes nothing and refuses a directory without a store. It calls problem with
// one line for every problem.
//
// It cannot notice that a whole record file is gone. The content of that object
// then counts as unused.
func CheckDir(ctx context.Context, dir string, problem func(string)) (Report, error) {
	dir, err := resolveDir(dir)
	if err != nil {
		return Report{}, err
	}
	l := layout{dir: dir}
	isNew, err := l.inspect()
	if err != nil {
		return Report{}, err
	}
	if isNew { // Maybe a disk that is not mounted
		return Report{}, fmt.Errorf("there is no store in %s", dir)
	}
	lock, err := lockFile(l.lock())
	if err != nil {
		return Report{}, err
	}
	defer func() { _ = lock.Close() }()
	index, err := loadIndex(l)
	if err != nil {
		return Report{}, err
	}
	s := &Store{layout: l, disk: osDisk{}, lock: lock, index: index, failed: make(chan struct{})}
	return s.Check(ctx, problem)
}

// Check looks at every record and every content, and compares the records with
// those in memory. It calls problem with one line for every problem. Other methods
// can be used in the meantime and are not held up. If they change something while
// Check looks at it, that is no problem.
//
// An error means that the check could not be completed.
func (s *Store) Check(ctx context.Context, problem func(string)) (Report, error) {
	report := Report{Started: time.Now().UTC()}
	s.mu.RLock()
	records := slices.Collect(maps.Values(s.index.records))
	s.mu.RUnlock()

	if err := s.checkRecords(ctx, records, &report, problem); err != nil {
		return Report{}, err
	}
	if err := s.checkContents(ctx, records, &report, problem); err != nil {
		return Report{}, err
	}
	if err := s.checkBlobFiles(ctx, &report, problem); err != nil {
		return Report{}, err
	}

	report.Finished = time.Now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastCheck = &report
	return report, nil
}

func (s *Store) checkRecords(ctx context.Context, records []Record, report *Report, problem func(string)) error {
	check := func(path string) error {
		report.Records++
		if err := s.checkRecord(path); isShortage(err) {
			return err
		} else if err != nil {
			report.RecordProblems++
			problem(oneLine(err))
		}
		return ctx.Err()
	}
	known := make(map[string]bool, len(records))
	for _, record := range records {
		path := s.layout.record(record.Name)
		known[path] = true
		if err := check(path); err != nil {
			return err
		}
	}
	// The rest was damaged when the store was opened, or is new
	return walkFolders(s.layout.folders(namesName), func(path string, _ fs.DirEntry) error {
		if known[path] {
			return nil
		}
		return check(path)
	})
}

// checkRecord compares a record file with the record in memory.
func (s *Store) checkRecord(path string) error {
	compare := func() error {
		record, err := readRecord(s.layout, path)
		if err != nil {
			return err
		}
		s.mu.RLock()
		defer s.mu.RUnlock()
		if s.index.records[record.Name] != record {
			return fmt.Errorf("record of %q is not the one that was written last: %s", record.Name, path)
		}
		return nil
	}
	if compare() == nil {
		return nil
	}
	// It may just have been changing
	s.commit.Lock()
	defer s.commit.Unlock()
	return compare()
}

func (s *Store) checkContents(ctx context.Context, records []Record, report *Report, problem func(string)) error {
	checked := make(map[Hash]bool)
	for _, record := range records {
		if record.Deleted || checked[record.Hash] {
			continue
		}
		checked[record.Hash] = true
		report.Contents++
		report.ContentBytes += record.Size
		switch err := s.checkContent(ctx, record); {
		case errors.Is(err, ErrDamaged): // Noted, and reported below with all objects that use it
		case ctx.Err() != nil || isShortage(err):
			return err
		case err != nil:
			report.ContentProblems++
			problem(oneLine(fmt.Errorf("object %q: %w", record.Name, err)))
		}
	}

	s.mu.RLock()
	damaged := s.index.damagedObjects()
	s.mu.RUnlock()
	for _, err := range damaged {
		report.ContentProblems++
		problem(oneLine(err))
	}
	return nil
}

// checkContent reads a content. Damage is noted like that found by other readers.
func (s *Store) checkContent(ctx context.Context, record Record) error {
	content, err := s.openContent(ctx, record)
	if err != nil {
		return err
	}
	defer func() { _ = content.Close() }()
	if _, err := io.Copy(io.Discard, content); err != nil {
		return err
	}
	s.forgetDamage(record.Hash) // Someone may have repaired the file by hand
	return nil
}

// isShortage reports whether the process lacks something to open a file, which
// says nothing about the file.
func isShortage(err error) bool {
	return errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE) || errors.Is(err, syscall.ENOMEM)
}

// checkBlobFiles looks for files that belong to no object.
func (s *Store) checkBlobFiles(ctx context.Context, report *Report, problem func(string)) error {
	return walkFolders(s.layout.folders(blobsName), func(path string, entry fs.DirEntry) error {
		hash, err := ParseHash(entry.Name())
		if err != nil || s.layout.blob(hash) != path {
			report.ContentProblems++
			problem(oneLine(fmt.Errorf("unknown file %s", path)))
			return ctx.Err()
		}
		s.mu.RLock()
		used := s.index.contents[hash] > 0
		s.mu.RUnlock()
		if used {
			return ctx.Err()
		}
		if info, err := entry.Info(); err == nil { // Otherwise it is gone by now
			report.Unused++
			report.UnusedBytes += info.Size()
		}
		return ctx.Err()
	})
}

// walkFolders calls visit for each entry in the folders until it returns an error.
func walkFolders(folders []string, visit func(path string, entry fs.DirEntry) error) error {
	for _, folder := range folders {
		entries, err := os.ReadDir(folder)
		if err != nil {
			return fmt.Errorf("failed to list folder: %w", err)
		}
		for _, entry := range entries {
			if err := visit(filepath.Join(folder, entry.Name()), entry); err != nil {
				return err
			}
		}
	}
	return nil
}

func oneLine(err error) string { return strings.ReplaceAll(err.Error(), "\n", " ") }

// Status is an overview of the store.
type Status struct {
	Objects int
	Bytes   int64 // Sum of the sizes of all objects
	Deleted int   // Records that stay behind for deleted objects

	Contents     int   // Objects with the same content share it
	ContentBytes int64 // Size of the contents

	Damaged   int     // Records and objects that are known to be damaged
	LastCheck *Report // Nil if none was completed since the store was opened
}

// Status returns an overview without looking at the disk.
func (s *Store) Status() (Status, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.failure != nil {
		return Status{}, s.failure
	}
	status := s.index.status()
	status.LastCheck = s.lastCheck
	return status, nil
}
