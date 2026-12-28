// Package store keeps contents of any size under names in a directory.
//
// The order in which files are written, renamed and synced makes the promises in
// chapter 3 of DESIGN.md hold. Chapter 4 explains it.
package store

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// Errors that callers can tell apart with errors.Is.
var (
	ErrInUse    = errors.New("data directory is in use by another process")
	ErrNotFound = errors.New("no such object")
	ErrDamaged  = errors.New("object is damaged")
	// ErrNoSpace means that the disk is full. The store is unchanged.
	ErrNoSpace = errors.New("no space left")
	// ErrBody means that the content could not be read from the caller. It also
	// wraps the reader's error.
	ErrBody = errors.New("failed to read content")
	// ErrHashMismatch means that the content is not the announced one.
	ErrHashMismatch = errors.New("content does not match the given hash")
	// ErrFailed means that the disk failed at a point where it is unknown whether
	// a change will survive. The store refuses everything from then on. Opening
	// it again finds out.
	ErrFailed = errors.New("store failed and must be opened again")
)

// ConditionError means that the object was not in the state that the caller had
// made a condition.
type ConditionError struct {
	Current Record // Deleted if there is no object
}

func (e *ConditionError) Error() string { return "object is not in the expected state" }

// Condition restricts a change to an expected state of the object. The zero value
// allows any state.
type Condition struct {
	Absent bool  // There must be no object
	Match  *Hash // There must be an object with this content
}

func (c Condition) check(current Record) error {
	if c.Absent && !current.Deleted || c.Match != nil && (current.Deleted || current.Hash != *c.Match) {
		return &ConditionError{Current: current}
	}
	return nil
}

// Store is an open data directory. Its methods can be called concurrently.
type Store struct {
	layout layout
	disk   disk
	lock   *os.File

	// commit is held while a change becomes visible, from checking its condition
	// to updating the index, so that changes happen one after another. Take it
	// before mu.
	commit sync.Mutex

	mu        sync.RWMutex // Guards the following; never held during disk access
	index     *index
	failure   error
	lastCheck *Report // Not changed after it was set

	isNew bool

	failed chan struct{} // Closed when failure is set
}

// Open opens the store in dir, which must exist, and initializes it if it is
// empty. Do not use it to look for damage: an empty directory may be a disk that
// is not mounted. The caller must Close the store.
//
// Records that cannot be read do not prevent opening. See Damage.
func Open(dir string) (*Store, error) { return open(dir, osDisk{}) }

func open(dir string, d disk) (s *Store, err error) {
	dir, err = resolveDir(dir)
	if err != nil {
		return nil, err
	}
	l := layout{dir: dir}
	// Do not put a lock file into a directory that belongs to something else
	if _, err := l.inspect(); err != nil {
		return nil, err
	}
	lock, err := lockFile(l.lock())
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = lock.Close()
		}
	}()

	// Another process may have changed the directory before the lock was free
	isNew, err := l.inspect()
	if err != nil {
		return nil, err
	}
	if isNew {
		if err := l.initialize(d); err != nil {
			return nil, err
		}
	}
	if err := l.clearTemp(d); err != nil {
		return nil, err
	}
	if err := l.syncFolders(d); err != nil {
		return nil, err
	}
	// Without a folder, the store would take the objects in it for new names
	index, err := loadIndex(l, func(err error) error { return err })
	if err != nil {
		return nil, err
	}
	s = newStore(l, d, index)
	s.lock, s.isNew = lock, isNew
	return s, nil
}

func newStore(l layout, d disk, index *index) *Store {
	return &Store{layout: l, disk: d, index: index, failed: make(chan struct{})}
}

// Close releases the data directory. No other method may be running or called
// afterwards.
func (s *Store) Close() error {
	if err := s.lock.Close(); err != nil {
		return fmt.Errorf("failed to release data directory: %w", err)
	}
	return nil
}

// IsNew reports whether Open found an empty directory and made a store of it.
func (s *Store) IsNew() bool { return s.isNew }

// Failed is closed when the store has failed as described at ErrFailed. The
// process should end then, so that the next one can open the store.
func (s *Store) Failed() <-chan struct{} { return s.failed }

// Damage returns an error for everything that is known to be damaged, or nil. That
// is
//   - the records that could not be read when the store was opened, whose objects
//     can be neither read nor changed,
//   - the records whose files a check found to be damaged since then. Their objects
//     can still be used, and storing them again repairs the files, and
//   - the objects whose content a reader found to be damaged. Storing the same
//     content again, under any name, repairs them.
func (s *Store) Damage() error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return errors.Join(s.index.damage()...)
}

// PutRequest describes an object to store.
type PutRequest struct {
	Name      string
	Type      string // Content type, only kept for the readers of the object
	Condition Condition
	Hash      *Hash // If set, the content must have this hash
	Body      io.Reader
}

// Put stores an object and returns its record. Created tells whether there was no
// object with this name before. The condition is checked before anything is read
// from the body, and once more before the change.
func (s *Store) Put(request PutRequest) (record Record, created bool, err error) {
	if err := ValidateName(request.Name); err != nil {
		return Record{}, false, err
	}
	if err := validateType(request.Type); err != nil {
		return Record{}, false, err
	}
	if _, err := s.expect(request.Name, request.Condition); err != nil {
		return Record{}, false, err
	}

	content, err := s.receive(request.Body)
	if err != nil {
		return Record{}, false, err
	}
	unused := content.path
	defer func() {
		if unused != "" {
			_ = s.disk.remove(unused) // Best effort; the next start removes it too
		}
	}()
	if request.Hash != nil && *request.Hash != content.hash {
		return Record{}, false, ErrHashMismatch
	}

	s.commit.Lock()
	defer s.commit.Unlock()
	current, err := s.expect(request.Name, request.Condition)
	if err != nil {
		return Record{}, false, err
	}
	unused = ""
	// Replace the blob even if it exists: the old one may be damaged
	if err := s.publish(content.path, s.layout.blob(content.hash)); err != nil {
		return Record{}, false, err
	}
	s.forgetDamage(content.hash)
	record, err = s.replaceRecord(current, Record{Hash: content.hash, Size: content.size, Type: request.Type})
	return record, current.Deleted, err
}

// Delete removes an object. Without a condition it succeeds if there is none.
func (s *Store) Delete(name string, condition Condition) error {
	if err := ValidateName(name); err != nil {
		return err
	}
	s.commit.Lock()
	defer s.commit.Unlock()
	current, err := s.expect(name, condition)
	if err != nil || current.Deleted {
		return err
	}
	_, err = s.replaceRecord(current, Record{Deleted: true})
	return err
}

// Object is an object that is being read. The caller must close Content.
type Object struct {
	Record  Record
	Content *Content
}

// Get opens an object for reading. Changes to the object do not affect the
// returned one.
func (s *Store) Get(ctx context.Context, name string) (*Object, error) {
	if err := ValidateName(name); err != nil {
		return nil, err
	}
	record, err := s.expect(name, Condition{})
	for err == nil && !record.Deleted {
		content, openErr := s.openContent(ctx, record)
		if openErr == nil {
			return &Object{Record: record, Content: content}, nil
		}
		// The content is swept soon after the object is replaced or deleted
		opened := record
		if record, err = s.expect(name, Condition{}); err == nil && record == opened {
			return nil, openErr
		}
	}
	if err != nil {
		return nil, err
	}
	return nil, ErrNotFound
}

// openContent opens the content of the record so that damage is noted.
func (s *Store) openContent(ctx context.Context, record Record) (*Content, error) {
	return openContent(ctx, s.layout, record, func(file *os.File, err error) { s.noteDamage(record.Hash, file, err) })
}

// Page is a part of the list of all objects.
type Page struct {
	Records []Record
	More    bool // There are objects after the last one
	// Unreadable is the number of records that cannot be read. Their objects are
	// missing in the list, and it is unknown where.
	Unreadable int
}

// List returns up to limit objects whose names start with prefix and come after
// the name after, in the order of the bytes of their names. To get all objects,
// pass the last name of each page as after of the next one. Objects that exist all
// the while are then listed exactly once. Others, that come or go, may be or not.
func (s *Store) List(prefix, after string, limit int) (Page, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.failure != nil {
		return Page{}, s.failure
	}
	records, more := s.index.list(prefix, after, limit)
	return Page{Records: records, More: more, Unreadable: len(s.index.unreadable)}, nil
}

// noteDamage remembers that the content with this hash is damaged. File is the one
// that a reader has open, or nil if there was none.
func (s *Store) noteDamage(hash Hash, file *os.File, cause error) {
	// The content may have been stored again since the reader opened it, or be
	// about to be
	s.commit.Lock()
	defer s.commit.Unlock()
	if current, err := os.Stat(s.layout.blob(hash)); err == nil && !isSameFile(file, current) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.index.contents[hash] > 0 { // Otherwise it may have been swept
		s.index.damagedContents[hash] = cause
	}
}

func isSameFile(file *os.File, info fs.FileInfo) bool {
	if file == nil {
		return false
	}
	opened, err := file.Stat()
	return err == nil && os.SameFile(opened, info)
}

func (s *Store) forgetDamage(hash Hash) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.index.damagedContents, hash)
}

// expect returns the latest record of the name if it meets the condition.
func (s *Store) expect(name string, condition Condition) (Record, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.failure != nil {
		return Record{}, s.failure
	}
	record, err := s.index.find(s.layout, name)
	if err != nil {
		return Record{}, err
	}
	return record, condition.check(record)
}

type receivedContent struct {
	path string
	hash Hash
	size int64
}

// receive writes the content to a synced temporary file.
func (s *Store) receive(body io.Reader) (_ receivedContent, err error) {
	file, err := s.disk.create(s.layout.tmp())
	if err != nil {
		return receivedContent{}, writeError(err)
	}
	path := file.Name()
	defer func() {
		if err != nil {
			_ = file.Close()
			_ = s.disk.remove(path) // Best effort; the next start removes it too
		}
	}()

	source := &sourceReader{reader: body}
	hasher := sha256.New()
	size, err := io.Copy(io.MultiWriter(file, hasher), source)
	if source.err != nil {
		return receivedContent{}, fmt.Errorf("%w: %w", ErrBody, source.err)
	}
	if err != nil {
		return receivedContent{}, writeError(err)
	}
	if err := file.Sync(); err != nil {
		return receivedContent{}, writeError(err)
	}
	if err := file.Close(); err != nil {
		return receivedContent{}, writeError(err)
	}
	return receivedContent{path: path, hash: Hash(hasher.Sum(nil)), size: size}, nil
}

// sourceReader keeps the error of the reader, to tell it from one of the disk.
type sourceReader struct {
	reader io.Reader
	err    error
}

func (r *sourceReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if err != nil && err != io.EOF {
		r.err = err
	}
	return n, err
}

// replaceRecord writes next as the successor of current, and returns it once it
// is durable. The caller must hold commit since reading current.
func (s *Store) replaceRecord(current, next Record) (Record, error) {
	next.Name = current.Name
	next.Version = current.Version + 1
	next.Modified = time.Now().UTC()

	data, err := encodeRecord(next)
	if err != nil {
		return Record{}, err
	}
	temp, err := writeTemp(s.disk, s.layout.tmp(), data)
	if err != nil {
		return Record{}, writeError(err) // Nothing refers to the file, so nothing has changed
	}
	if err := s.publish(temp, s.layout.record(next.Name)); err != nil {
		return Record{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.index.set(next)
	return next, nil
}

// publish moves a synced temporary file to its place and makes that durable. On
// failure the file is gone. If it is unknown whether the move will survive, the
// store fails.
func (s *Store) publish(temp, path string) error {
	// Before the rename, while a lack of file descriptors does no harm yet
	folder, err := s.disk.openFolder(filepath.Dir(path))
	if err != nil {
		_ = s.disk.remove(temp) // Best effort; the next start removes it too
		return writeError(err)
	}
	defer func() { _ = folder.Close() }()
	if err := s.disk.rename(temp, path); err != nil {
		if isNoSpace(err) { // The folder cannot grow; the file is where it was
			_ = s.disk.remove(temp) // Best effort; the next start removes it too
			return writeError(err)
		}
		return s.fail(err)
	}
	if err := folder.Sync(); err != nil {
		return s.fail(err)
	}
	return nil
}

// fail stops the store for good. Going on would mean guessing what is on disk.
func (s *Store) fail(cause error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failure == nil {
		s.failure = fmt.Errorf("%w: %w", ErrFailed, cause)
		close(s.failed)
	}
	return s.failure
}

func writeError(err error) error {
	if isNoSpace(err) {
		return fmt.Errorf("%w: %w", ErrNoSpace, err)
	}
	return fmt.Errorf("failed to write to data directory: %w", err)
}

func isNoSpace(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
}
