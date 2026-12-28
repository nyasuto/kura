package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strings"
	"time"
)

// Report is the result of a check.
type Report struct {
	Started, Finished time.Time

	Records      int   // Number of records, including those of deleted objects
	Contents     int   // Number of contents that belong to objects
	ContentBytes int64 // Their size

	RecordProblems  int // Damaged, missing and unknown records, and their folders
	ContentProblems int // Objects with a damaged or missing content, unknown files, and folders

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
	lock, err := lockFileToRead(l.lock())
	switch {
	case errors.Is(err, fs.ErrNotExist): // A copy. A process that uses it would have created the file
	case err != nil:
		return Report{}, err
	default:
		defer func() { _ = lock.Close() }()
	}
	index, err := loadIndex(l, func(error) error { return nil }) // Check tells about them
	if err != nil {
		return Report{}, err
	}
	return newStore(l, osDisk{}, index).Check(ctx, problem)
}

// Check looks at every record and every content, and compares the records with
// those in memory. It calls problem with one line for every problem. Other methods
// can be used in the meantime and are not held up. If they change something while
// Check looks at it, that is no problem.
//
// An error means that the check could not be completed.
func (s *Store) Check(ctx context.Context, problem func(string)) (Report, error) {
	c := checker{store: s, report: Report{Started: time.Now().UTC()}, problem: problem}
	s.mu.RLock()
	records := slices.Collect(maps.Values(s.index.records))
	unreadable := slices.Collect(maps.Keys(s.index.unreadable))
	s.mu.RUnlock()

	if err := c.checkRecords(ctx, records, unreadable); err != nil {
		return Report{}, err
	}
	if err := c.checkContents(ctx, records); err != nil {
		return Report{}, err
	}
	if err := c.checkBlobFiles(ctx); err != nil {
		return Report{}, err
	}

	c.report.Finished = time.Now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastCheck = &c.report
	return c.report, nil
}

// checker is a check that is under way. Its methods return an error if it cannot
// go on.
type checker struct {
	store   *Store
	report  Report
	problem func(string)
}

// found counts a problem and tells about it, unless the error means that the
// check cannot go on.
func (c *checker) found(count *int, err error) error {
	if isShortage(err) {
		return err
	}
	*count++
	c.problem(strings.ReplaceAll(err.Error(), "\n", " "))
	return nil
}

func (c *checker) checkRecords(ctx context.Context, records []Record, unreadable []string) error {
	seen := make(map[string]bool, len(records)+len(unreadable))
	check := func(path, name string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		seen[path] = true
		c.report.Records++
		if err := c.store.checkRecord(path, name); err != nil {
			return c.found(&c.report.RecordProblems, err)
		}
		return nil
	}
	for _, record := range records {
		if err := check(c.store.layout.record(record.Name), record.Name); err != nil {
			return err
		}
	}
	for _, path := range unreadable {
		if err := check(path, ""); err != nil {
			return err
		}
	}
	return walkFolders(c.store.layout.folders(namesName), func(path string, _ fs.DirEntry) error {
		if seen[path] {
			return nil
		}
		return check(path, "") // New since the check began, or put there by someone else
	}, func(err error) error { return c.found(&c.report.RecordProblems, err) })
}

// checkRecord compares a record file with the record in memory. The name is empty
// if it is unknown.
func (s *Store) checkRecord(path, name string) error {
	if s.compareRecord(path) == nil && !s.isRecordDamaged(name) {
		return nil
	}
	// It may just have been changing
	s.commit.Lock()
	defer s.commit.Unlock()
	err := s.compareRecord(path)
	if isShortage(err) {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case err == nil: // Someone may have repaired the file by hand
		delete(s.index.damagedRecords, name)
	case name == "":
		s.index.unreadable[path] = err
	default:
		err = fmt.Errorf("object %q: %w", name, err)
		s.index.damagedRecords[name] = err
	}
	return err
}

func (s *Store) compareRecord(path string) error {
	record, err := readRecord(s.layout, path)
	if err != nil {
		return err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	switch current, ok := s.index.records[record.Name]; {
	case !ok:
		return fmt.Errorf("record of %q was not there when the store was opened, or damaged: %s", record.Name, path)
	case current != record:
		return fmt.Errorf("record of %q is not the one that was written last: %s", record.Name, path)
	}
	return nil
}

func (s *Store) isRecordDamaged(name string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.index.damagedRecords[name] != nil
}

func (c *checker) checkContents(ctx context.Context, records []Record) error {
	checked := make(map[Hash]bool)
	for _, record := range records {
		if record.Deleted || checked[record.Hash] {
			continue
		}
		checked[record.Hash] = true
		c.report.Contents++
		c.report.ContentBytes += record.Size

		err := c.store.checkContent(ctx, record)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil || errors.Is(err, ErrDamaged) { // Damage is noted, see below
			continue
		}
		if err := c.found(&c.report.ContentProblems, fmt.Errorf("object %q: %w", record.Name, err)); err != nil {
			return err
		}
	}

	c.store.mu.RLock()
	damaged := c.store.index.damagedObjects()
	c.store.mu.RUnlock()
	for _, err := range damaged {
		if err := c.found(&c.report.ContentProblems, err); err != nil {
			return err
		}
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
	s.noteRepair(record.Hash, content.file)
	return nil
}

// noteRepair forgets damage that someone may have repaired by hand. File is the
// one that was just found to be good.
func (s *Store) noteRepair(hash Hash, file *os.File) {
	s.mu.RLock()
	noted := s.index.damagedContents[hash] != nil
	s.mu.RUnlock()
	if !noted {
		return
	}
	s.commit.Lock()
	defer s.commit.Unlock()
	if current, err := os.Stat(s.layout.blob(hash)); err == nil && isSameFile(file, current) {
		s.forgetDamage(hash)
	}
}

// checkBlobFiles looks for files that belong to no object.
func (c *checker) checkBlobFiles(ctx context.Context) error {
	s := c.store
	return walkFolders(s.layout.folders(blobsName), func(path string, entry fs.DirEntry) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		hash, ok := s.layout.parseBlob(path, entry)
		if !ok {
			return c.found(&c.report.ContentProblems, fmt.Errorf("unknown file %s", path))
		}
		s.mu.RLock()
		used := s.index.contents[hash] > 0
		s.mu.RUnlock()
		if used {
			return nil
		}
		if info, err := entry.Info(); err == nil { // Otherwise it is gone by now
			c.report.Unused++
			c.report.UnusedBytes += info.Size()
		}
		return nil
	}, func(err error) error { return c.found(&c.report.ContentProblems, err) })
}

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
