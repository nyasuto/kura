package store

import (
	"io"
	"os"
)

// disk does everything that changes the data directory. Tests replace it to make
// single steps fail and to find out what a power cut would leave behind. They do
// not notice if osDisk no longer syncs: watch it with strace after changing it.
type disk interface {
	// create makes a new file with a unique name in dir.
	create(dir string) (diskFile, error)
	mkdir(path string) error
	rename(from, to string) error
	remove(path string) error
	openFolder(path string) (diskFolder, error)
}

type diskFile interface {
	io.WriteCloser
	Name() string
	Sync() error
}

type diskFolder interface {
	io.Closer
	// Sync makes the files that were created in, renamed to or removed from the
	// folder survive a power cut.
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

func (osDisk) openFolder(path string) (diskFolder, error) {
	folder, err := os.Open(path)
	if err != nil {
		return nil, err // Not a nil *os.File in a non-nil interface
	}
	return folder, nil
}

func syncFolder(d disk, path string) error {
	folder, err := d.openFolder(path)
	if err != nil {
		return err
	}
	defer func() { _ = folder.Close() }()
	return folder.Sync()
}
