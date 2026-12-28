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
type index struct {
	records map[string]Record // By name; deleted objects too

	// Record files that cannot be read, by path. The names in them are unknown,
	// but each path follows from the name.
	damaged map[string]error

	// Contents that a reader found to be damaged. They may not belong to any
	// object any more.
	damagedContents map[Hash]error
}

// loadIndex reads all record files.
func loadIndex(l layout) (*index, error) {
	idx := &index{
		records:         make(map[string]Record),
		damaged:         make(map[string]error),
		damagedContents: make(map[Hash]error),
	}
	for _, folder := range l.folders(namesName) {
		entries, err := os.ReadDir(folder)
		if err != nil {
			return nil, fmt.Errorf("failed to list records: %w", err)
		}
		for _, entry := range entries {
			path := filepath.Join(folder, entry.Name())
			record, err := readRecord(l, path)
			if err != nil {
				idx.damaged[path] = err
				continue
			}
			idx.set(record)
		}
	}
	return idx, nil
}

// set adds the record or replaces the previous one of the same name. All changes
// go through here.
func (idx *index) set(record Record) { idx.records[record.Name] = record }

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
