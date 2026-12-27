package main

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// lockWorkdir makes the caller the only one continuing work in dir, across
// delegate processes, until unlock is called or the process ends. It locks the
// directory itself, so no lock file is left behind.
func lockWorkdir(dir string) (unlock func(), err error) {
	f, err := os.Open(dir) //nolint:gosec // G304: dir is a workdir delegate recorded
	if err != nil {
		return nil, fmt.Errorf("lock workdir: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("workdir %s is in use by another run: wait for it to finish", dir)
		}
		return nil, fmt.Errorf("lock workdir %s: %w", dir, err)
	}
	return func() { _ = f.Close() }, nil
}
