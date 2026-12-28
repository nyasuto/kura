package store

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
)

// ErrNotSwept means that Sweep has removed nothing because the records are damaged
// or incomplete. A lost one may be the only one that points to some content.
var ErrNotSwept = errors.New("unused contents are kept")

// Swept tells what Sweep has removed.
type Swept struct {
	Contents int
	Bytes    int64
}

// Sweep removes the contents that belong to no object. They stay behind when an
// object is replaced or deleted, or when a change is interrupted. Other methods can
// be used in the meantime; changes wait for the removal of at most one content.
//
// If some cannot be removed, it goes on with the others and returns the first error
// in the end. With an error, Swept tells what was removed nevertheless.
func (s *Store) Sweep(ctx context.Context) (Swept, error) {
	var swept Swept
	var failure error
	noteFailure := func(err error) error {
		if failure == nil {
			failure = err
		}
		return nil
	}
	err := walkFolders(s.layout.folders(blobsName), func(path string, entry fs.DirEntry) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		hash, ok := s.layout.parseBlob(path, entry)
		if !ok {
			return nil // A check tells about it
		}
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return noteFailure(fmt.Errorf("failed to look at content: %w", err))
		}
		removed, err := s.removeUnused(hash)
		if removed {
			swept.Contents++
			swept.Bytes += info.Size()
		}
		if errors.Is(err, ErrNotSwept) || errors.Is(err, ErrFailed) {
			return err // The same for all contents
		}
		if err != nil {
			return noteFailure(err)
		}
		return nil
	}, noteFailure)
	if err == nil {
		err = failure
	}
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
	incomplete := s.index.checkComplete()
	used := s.index.contents[hash] > 0
	s.mu.RUnlock()
	switch {
	case failure != nil: // The latest record may not be in the index
		return false, failure
	case used:
		return false, nil
	case incomplete != nil:
		return false, fmt.Errorf("%w: %w", ErrNotSwept, incomplete)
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
