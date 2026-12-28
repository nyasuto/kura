package store

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
)

// ErrNotSwept means that Sweep has removed nothing because a record is damaged. It
// may be the only one that points to some content.
var ErrNotSwept = errors.New("unused contents are kept while records are damaged")

// Swept tells what Sweep has removed.
type Swept struct {
	Contents int
	Bytes    int64
}

// Sweep removes the contents that belong to no object. They stay behind when an
// object is replaced or deleted, or when a change is interrupted. Other methods can
// be used in the meantime; changes wait for the removal of at most one content.
//
// With an error, Swept tells what was removed before.
func (s *Store) Sweep(ctx context.Context) (Swept, error) {
	var swept Swept
	err := walkFolders(s.layout.folders(blobsName), func(path string, entry fs.DirEntry) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		hash, err := ParseHash(entry.Name())
		if err != nil || s.layout.blob(hash) != path || !entry.Type().IsRegular() {
			return nil // Not made by us. A check tells about it
		}
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("failed to look at content: %w", err)
		}
		removed, err := s.removeUnused(hash)
		if removed {
			swept.Contents++
			swept.Bytes += info.Size()
		}
		return err
	}, func(err error) error { return err })
	return swept, err
}

// removeUnused removes a content unless an object uses it. This is the only place
// that removes data which was once stored.
//
// The folder is not synced: after a power cut, the file may be back and is removed
// again. The records that pointed to it cannot come back, because a change only
// reaches the index once its record is durable.
func (s *Store) removeUnused(hash Hash) (removed bool, err error) {
	// Not between the moments when a change stores its content and its record
	s.commit.Lock()
	defer s.commit.Unlock()

	s.mu.RLock()
	failure := s.failure
	damaged := len(s.index.unreadable) + len(s.index.damagedRecords)
	used := s.index.contents[hash] > 0
	s.mu.RUnlock()
	switch {
	case failure != nil: // The latest record may not be in the index
		return false, failure
	case damaged > 0:
		return false, fmt.Errorf("%w: %d", ErrNotSwept, damaged)
	case used:
		return false, nil
	}
	err = s.disk.remove(s.layout.blob(hash))
	if errors.Is(err, fs.ErrNotExist) { // Another sweep was faster
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to remove unused content: %w", err)
	}
	return true, nil
}
