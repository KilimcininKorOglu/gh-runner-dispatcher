// Package atomicfs replaces files so that a reader never sees a partial write.
package atomicfs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// WriteFile writes data to a temporary file in the target's directory, syncs it,
// sets perm and renames it over path. The directory is synced afterwards so the
// rename survives a crash.
func WriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	name := tmp.Name()
	if err := writeAndClose(tmp, data, perm); err != nil {
		return removeAfter(name, err)
	}
	if err := os.Rename(name, path); err != nil {
		return removeAfter(name, fmt.Errorf("rename temp file: %w", err))
	}
	return syncDir(dir)
}

func writeAndClose(f *os.File, data []byte, perm os.FileMode) error {
	err := writeSynced(f, data, perm)
	if cerr := f.Close(); cerr != nil {
		err = errors.Join(err, fmt.Errorf("close temp file: %w", cerr))
	}
	return err
}

func writeSynced(f *os.File, data []byte, perm os.FileMode) error {
	if _, err := f.Write(data); err != nil {
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := f.Chmod(perm); err != nil {
		return fmt.Errorf("chmod temp file: %w", err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("sync temp file: %w", err)
	}
	return nil
}

func removeAfter(name string, cause error) error {
	if err := os.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
		return errors.Join(cause, fmt.Errorf("remove temp file: %w", err))
	}
	return cause
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("open dir for sync: %w", err)
	}
	err = d.Sync()
	if err != nil {
		err = fmt.Errorf("sync dir: %w", err)
	}
	if cerr := d.Close(); cerr != nil {
		err = errors.Join(err, fmt.Errorf("close dir: %w", cerr))
	}
	return err
}
