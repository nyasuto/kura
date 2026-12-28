//go:build unix

package store

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// lockFile locks the file at path, creating it if needed, until the returned
// file is closed or the process ends. The file itself stays.
func lockFile(path string) (*os.File, error) {
	return openAndLock(path, os.O_CREATE|os.O_RDWR, syscall.LOCK_EX)
}

// lockFileToRead locks the file at path against lockFile, but not against other
// readers. It changes nothing and needs no permission to write.
func lockFileToRead(path string) (*os.File, error) {
	return openAndLock(path, os.O_RDONLY, syscall.LOCK_SH)
}

func openAndLock(path string, flags, lock int) (*os.File, error) {
	file, err := os.OpenFile(path, flags, 0o600)
	if err != nil {
		return nil, fmt.Errorf("failed to open lock file: %w", err)
	}
	err = syscall.Flock(int(file.Fd()), lock|syscall.LOCK_NB)
	if err == nil {
		return file, nil
	}
	_ = file.Close()
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return nil, ErrInUse
	}
	return nil, fmt.Errorf("failed to lock %s: %w", path, err)
}
