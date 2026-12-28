package store

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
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

	// Record files that cannot be read, by path. The names in them are unknown,
	// but each path follows from the name.
	damaged map[string]error

	// Contents that a reader found to be damaged. They may not belong to any
	// object any more.
	damagedContents map[Hash]error
}

// loadIndex reads all record files.
func loadIndex(l layout) (*index, error) {
	var records []Record
	damaged := make(map[string]error)
	for _, folder := range l.folders(namesName) {
		entries, err := os.ReadDir(folder)
		if err != nil {
			return nil, fmt.Errorf("failed to list records: %w", err)
		}
		for _, entry := range entries {
			path := filepath.Join(folder, entry.Name())
			record, err := readRecord(l, path)
			if err != nil {
				damaged[path] = err
				continue
			}
			records = append(records, record)
		}
	}
	return newIndex(records, damaged), nil
}

func newIndex(records []Record, damaged map[string]error) *index {
	idx := &index{
		records:         make(map[string]Record, len(records)),
		damaged:         damaged,
		damagedContents: make(map[Hash]error),
	}
	for _, record := range records {
		idx.records[record.Name] = record
		if !record.Deleted {
			idx.names = append(idx.names, record.Name)
		}
	}
	slices.Sort(idx.names)
	return idx
}

// set adds the record or replaces the previous one of the same name.
func (idx *index) set(record Record) {
	idx.records[record.Name] = record
	position, listed := slices.BinarySearch(idx.names, record.Name)
	switch {
	case !listed && !record.Deleted:
		idx.names = slices.Insert(idx.names, position, record.Name)
	case listed && record.Deleted:
		idx.names = slices.Delete(idx.names, position, position+1)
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

// find returns the latest record of the name, which may be that of a deleted
// object. Without a record it returns one with version 0 that counts as deleted.
func (idx *index) find(l layout, name string) (Record, error) {
	if record, ok := idx.records[name]; ok {
		return record, nil
	}
	if err, ok := idx.damaged[l.record(name)]; ok {
		return Record{}, fmt.Errorf("%w: %w", ErrDamaged, err)
	}
	return Record{Name: name, Deleted: true}, nil
}

// damage returns an error for each damaged record and object, or nil.
func (idx *index) damage() error {
	errs := slices.Collect(maps.Values(idx.damaged))
	if len(idx.damagedContents) > 0 { // Usually there is no need to look at all records
		for name, record := range idx.records {
			if err, ok := idx.damagedContents[record.Hash]; ok && !record.Deleted {
				errs = append(errs, fmt.Errorf("object %q: %w", name, err))
			}
		}
	}
	slices.SortFunc(errs, func(a, b error) int { return strings.Compare(a.Error(), b.Error()) })
	return errors.Join(errs...)
}
