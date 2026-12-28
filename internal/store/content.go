package store

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
)

// Content reads the content of an object and compares it with the hash in the
// record on the way. If it is damaged, the read that reaches the last byte fails
// with an error that wraps ErrDamaged. So nobody ever has a complete but wrong
// content, not even in several parts, like a client that continues after a
// broken connection.
//
// Parts without the last byte are not checked.
type Content struct {
	ctx    context.Context // Ends the reading, which can take long after the caller is gone
	file   *os.File
	record Record
	report func(*os.File, error) // Called when the content is damaged

	offset int64
	hasher hash.Hash // Of the first hashed bytes
	hashed int64
	err    error
}

// openContent opens the blob that the record points to.
func openContent(ctx context.Context, l layout, record Record, report func(*os.File, error)) (*Content, error) {
	file, err := os.Open(l.blob(record.Hash))
	if errors.Is(err, fs.ErrNotExist) {
		err = fmt.Errorf("%w: content is missing: %w", ErrDamaged, err)
		report(nil, err)
		return nil, err
	}
	if err != nil { // Such as too many open files, which says nothing about the content
		return nil, fmt.Errorf("failed to open content: %w", err)
	}
	info, err := file.Stat()
	if err == nil && info.Size() != record.Size {
		err = fmt.Errorf("%w: content has %d instead of %d bytes: %s", ErrDamaged, info.Size(), record.Size, file.Name())
		report(file, err)
	}
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return &Content{ctx: ctx, file: file, record: record, report: report, hasher: sha256.New()}, nil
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
	n, err := contextReader{c.ctx, c.file}.Read(p[:min(int64(len(p)), remaining)])
	if err != nil {
		return 0, c.fail(err)
	}
	if c.offset == c.hashed {
		_, _ = c.hasher.Write(p[:n]) // Never fails
		c.hashed += int64(n)
	}
	c.offset += int64(n)
	if c.offset == c.record.Size {
		if err := c.verify(); err != nil {
			return 0, c.fail(err)
		}
	}
	return n, nil
}

// verify compares the whole content with its hash. It reads what was not read in
// order from the beginning once more.
func (c *Content) verify() error {
	rest := io.NewSectionReader(c.file, c.hashed, c.record.Size-c.hashed)
	n, err := io.Copy(c.hasher, contextReader{c.ctx, rest})
	if err != nil {
		return err
	}
	c.hashed += n
	if c.hashed != c.record.Size || Hash(c.hasher.Sum(nil)) != c.record.Hash {
		return errors.New("it does not match its hash")
	}
	return nil
}

// fail ends the reading. A file that could be opened but not read counts as
// damaged, too.
func (c *Content) fail(cause error) error {
	if err := c.ctx.Err(); err != nil { // This says nothing about the content
		c.err = err
		return err
	}
	if errors.Is(cause, io.EOF) { // The file was cut since it was opened
		cause = io.ErrUnexpectedEOF
	}
	c.err = fmt.Errorf("%w: failed to read content: %w: %s", ErrDamaged, cause, c.file.Name())
	c.report(c.file, c.err)
	return c.err
}

// contextReader reads until ctx is done.
type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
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
