package store

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strings"
	"syscall"
)

// index holds all records in memory. It only contains records that are durable
// on disk. It is not safe for concurrent use.
//
// What follows from the records is set up by newIndex and updated by set.
type index struct {
	records map[string]Record // By name; deleted objects too

	// Names of the objects that are not deleted, in the order of their bytes.
	// Adding one moves the names behind it. With 100,000 names that takes far less
	// time than the syncs that every change needs. With a million it takes some
	// milliseconds, in which readers wait, too; many more would need a tree.
	names []string

	// Number of objects that use a content. Unused ones are not in the map.
	contents     map[Hash]int
	bytes        int64 // Sum of the sizes of all objects
	contentBytes int64 // Like bytes, but contents that several objects share count once

	// Record files that could not be read when the store was opened, by path. The
	// names in them are unknown, but each path follows from the name. A check adds
	// files that it finds and that are not in memory.
	unreadable map[string]error

	missingFolders int // Those with records that could not be listed

	// Damage that a check found since then in the files of the records above, by
	// name. The records in memory are still good.
	damagedRecords map[string]error

	// Used contents that a reader found to be damaged.
	damagedContents map[Hash]error
}

// loadIndex reads all record files. It calls failed for a folder that cannot be
// listed, and leaves out its records if that returns nil.
func loadIndex(l layout, failed func(error) error) (*index, error) {
	var records []Record
	missingFolders := 0
	unreadable := make(map[string]error)
	err := walkFolders(l.folders(namesName), func(path string, _ fs.DirEntry) error {
		record, err := readRecord(l, path)
		switch {
		case isShortage(err):
			return err
		case err != nil:
			unreadable[path] = err
		default:
			records = append(records, record)
		}
		return nil
	}, func(err error) error { missingFolders++; return failed(err) })
	if err != nil {
		return nil, fmt.Errorf("failed to read records: %w", err)
	}
	idx := newIndex(records, unreadable)
	idx.missingFolders = missingFolders
	return idx, nil
}

func newIndex(records []Record, unreadable map[string]error) *index {
	idx := &index{
		records:         make(map[string]Record, len(records)),
		contents:        make(map[Hash]int),
		unreadable:      unreadable,
		damagedRecords:  make(map[string]error),
		damagedContents: make(map[Hash]error),
	}
	for _, record := range records {
		idx.records[record.Name] = record
		if !record.Deleted {
			idx.names = append(idx.names, record.Name)
			idx.use(record, 1)
		}
	}
	slices.Sort(idx.names)
	return idx
}

// set adds the record or replaces the previous one of the same name.
func (idx *index) set(record Record) {
	if old, ok := idx.records[record.Name]; ok && !old.Deleted {
		idx.use(old, -1)
	}
	if !record.Deleted {
		idx.use(record, 1)
	}
	idx.records[record.Name] = record
	delete(idx.damagedRecords, record.Name) // It has a new file
	position, listed := slices.BinarySearch(idx.names, record.Name)
	switch {
	case !listed && !record.Deleted:
		idx.names = slices.Insert(idx.names, position, record.Name)
	case listed && record.Deleted:
		idx.names = slices.Delete(idx.names, position, position+1)
	}
}

// use counts one object more (1) or less (-1) with the content of the record.
func (idx *index) use(record Record, change int) {
	before := idx.contents[record.Hash]
	after := before + change
	idx.bytes += int64(change) * record.Size
	if before == 0 {
		idx.contentBytes += record.Size
	}
	if after > 0 {
		idx.contents[record.Hash] = after
		return
	}
	idx.contentBytes -= record.Size
	delete(idx.contents, record.Hash)
	delete(idx.damagedContents, record.Hash)
}

func (idx *index) status() Status {
	return Status{
		Objects: len(idx.names), Bytes: idx.bytes, Deleted: len(idx.records) - len(idx.names),
		Contents: len(idx.contents), ContentBytes: idx.contentBytes, Damaged: len(idx.damage()),
	}
}

// list returns the records of the first objects whose names start with prefix and
// come after the name after, up to limit, and whether there are more.
func (idx *index) list(prefix, after string, limit int) (records []Record, more bool) {
	position, found := slices.BinarySearch(idx.names, max(prefix, after))
	if found && after >= prefix {
		position++
	}
	for _, name := range idx.names[position:] {
		if !strings.HasPrefix(name, prefix) {
			break
		}
		if len(records) == limit {
			return records, true
		}
		records = append(records, idx.records[name])
	}
	return records, false
}

func readRecord(l layout, path string) (Record, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Record{}, fmt.Errorf("failed to read record: %w", err)
	}
	record, err := decodeRecord(data)
	if err != nil {
		return Record{}, fmt.Errorf("damaged record %s: %w", path, err)
	}
	if l.record(record.Name) != path {
		return Record{}, fmt.Errorf("damaged record %s: it belongs to another name, %q", path, record.Name)
	}
	return record, nil
}

// isShortage reports whether the process lacks something to open a file, which
// says nothing about the file.
func isShortage(err error) bool {
	return errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE) || errors.Is(err, syscall.ENOMEM)
}

// find returns the latest record of the name, which may be that of a deleted
// object. Without a record it returns one with version 0 that counts as deleted.
func (idx *index) find(l layout, name string) (Record, error) {
	if record, ok := idx.records[name]; ok {
		return record, nil
	}
	if err, ok := idx.unreadable[l.record(name)]; ok {
		return Record{}, fmt.Errorf("%w: %w", ErrDamaged, err)
	}
	return Record{Name: name, Deleted: true}, nil
}

// damage returns an error for each damaged record and object.
func (idx *index) damage() []error {
	return append(idx.recordDamage(), idx.damagedObjects()...)
}

// recordDamage returns an error for each damaged record.
func (idx *index) recordDamage() []error {
	return sortedErrors(slices.AppendSeq(slices.Collect(maps.Values(idx.unreadable)), maps.Values(idx.damagedRecords)))
}

// checkComplete returns an error if there may be records that are not in memory,
// now or after the next start. The contents of their objects look unused. Whatever
// makes records unavailable has to be known here.
func (idx *index) checkComplete() error {
	damage := idx.recordDamage()
	switch {
	case idx.missingFolders > 0:
		return fmt.Errorf("%d folders with records are missing", idx.missingFolders)
	case len(damage) > 0:
		return fmt.Errorf("%d records are damaged, first %w", len(damage), damage[0])
	case len(idx.records) == 0: // The record of a deleted object stays, so there should be some
		return errors.New("there are no records at all")
	}
	return nil
}

// damagedObjects returns an error for each object with a damaged content.
func (idx *index) damagedObjects() []error {
	if len(idx.damagedContents) == 0 { // Usually there is no need to look at all records
		return nil
	}
	var errs []error
	for name, record := range idx.records {
		if err, ok := idx.damagedContents[record.Hash]; ok && !record.Deleted {
			errs = append(errs, fmt.Errorf("object %q: %w", name, err))
		}
	}
	return sortedErrors(errs)
}

func sortedErrors(errs []error) []error {
	slices.SortFunc(errs, func(a, b error) int { return strings.Compare(a.Error(), b.Error()) })
	return errs
}
