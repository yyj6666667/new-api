//go:build linux

package service

import (
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// Keep the descriptor open for the life of the coordinator. The lock file
// lives outside disposable socket and PID directories and is never unlinked.
func acquireProviderLock(path string) (*os.File, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("provider coordinator requires an absolute lock file path")
	}
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_CREAT|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	info, err := f.Stat()
	if err == nil && (!info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0) {
		err = errors.New("provider coordinator lock must be a private regular file")
	}
	if err == nil {
		err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}
