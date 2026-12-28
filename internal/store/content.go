package store

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
)

// Content reads the content of an object and compares it with the hash in the
// record on the way. If it is damaged, a reader of the whole content gets an error
// that wraps ErrDamaged instead of the last bytes, and so never has a complete
// but wrong content.
//
// Reading only a part, or not in order from the beginning, cannot be checked.
type Content struct {
	file   *os.File
	record Record
	report func(error) // Called with every error

	offset int64
	hasher hash.Hash // Of the first hashed bytes
	hashed int64
	err    error
}

// openContent opens the blob that the record points to.
func openContent(l layout, record Record, report func(error)) (*Content, error) {
	file, err := os.Open(l.blob(record.Hash))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: content of %q is missing: %w", ErrDamaged, record.Name, err)
	}
	if err != nil { // Such as too many open files, which says nothing about the content
		return nil, fmt.Errorf("failed to open content of %q: %w", record.Name, err)
	}
	info, err := file.Stat()
	if err == nil && info.Size() != record.Size {
		err = fmt.Errorf("%w: content of %q has %d instead of %d bytes: %s",
			ErrDamaged, record.Name, info.Size(), record.Size, file.Name())
	}
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return &Content{file: file, record: record, report: report, hasher: sha256.New()}, nil
}

// Read implements io.Reader.
func (c *Content) Read(p []byte) (int, error) {
	if c.err != nil {
		return 0, c.err
	}
	remaining := c.record.Size - c.offset
	if remaining <= 0 {
		return 0, io.EOF
	}
	n, err := c.file.Read(p[:min(int64(len(p)), remaining)])
	if err != nil {
		if err == io.EOF { // It was cut since it was opened
			err = ErrDamaged
		}
		return 0, c.fail(fmt.Errorf("failed to read content of %q: %w", c.record.Name, err))
	}
	if c.offset == c.hashed {
		_, _ = c.hasher.Write(p[:n]) // Never fails
		c.hashed += int64(n)
	}
	c.offset += int64(n)
	if c.offset == c.record.Size && c.hashed == c.record.Size && Hash(c.hasher.Sum(nil)) != c.record.Hash {
		return 0, c.fail(fmt.Errorf("%w: content of %q does not match its hash: %s", ErrDamaged, c.record.Name, c.file.Name()))
	}
	return n, nil
}

func (c *Content) fail(err error) error {
	c.err = err
	c.report(err)
	return err
}

// Seek implements io.Seeker.
func (c *Content) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		offset += c.offset
	case io.SeekEnd:
		offset += c.record.Size
	}
	offset, err := c.file.Seek(offset, io.SeekStart)
	if err != nil {
		return 0, err
	}
	c.offset = offset
	if offset == 0 {
		c.hasher.Reset()
		c.hashed = 0
	}
	return offset, nil
}

// Err returns the error that ended the reading, or nil. It is meant for callers
// that hand the content to a function that hides it.
func (c *Content) Err() error { return c.err }

// Close implements io.Closer.
func (c *Content) Close() error { return c.file.Close() }
