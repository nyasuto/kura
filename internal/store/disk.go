package store

import (
	"io"
	"os"
	"path/filepath"
)

// disk does everything that changes the data directory. Tests replace it to make
// single steps fail and to find out what a power cut would leave behind.
type disk interface {
	// create makes a new file with a unique name in dir.
	create(dir string) (diskFile, error)
	mkdir(path string) error
	rename(from, to string) error
	remove(path string) error
	// syncDir makes the files that were created in, renamed to or removed from
	// dir survive a power cut.
	syncDir(dir string) error
}

type diskFile interface {
	io.WriteCloser
	Name() string
	Sync() error
}

type osDisk struct{}

func (osDisk) create(dir string) (diskFile, error) {
	file, err := os.CreateTemp(dir, "")
	if err != nil {
		return nil, err // Not a nil *os.File in a non-nil interface
	}
	return file, nil
}

func (osDisk) mkdir(path string) error      { return os.Mkdir(path, 0o700) }
func (osDisk) rename(from, to string) error { return os.Rename(from, to) }
func (osDisk) remove(path string) error     { return os.Remove(path) }

func (osDisk) syncDir(dir string) error {
	d, err := os.Open(filepath.Clean(dir))
	if err != nil {
		return err
	}
	if err := d.Sync(); err != nil {
		_ = d.Close()
		return err
	}
	return d.Close()
}
