package sqlitedb

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
)

// Files implements dbdriver.Lifecycle for stores kept in one SQLite file:
// the location is the file's path, and its -wal and -shm files go with it.
type Files struct{}

var suffixes = []string{"", "-wal", "-shm"}

// Exists reports whether the database file exists.
func (Files) Exists(_ context.Context, path string) (bool, error) {
	_, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// Install copies a snapshot to path, which must not exist. The copy is
// written beside path and renamed into place, so a crash never leaves a
// half-written database.
func (Files) Install(_ context.Context, path, snapshot string) error {
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("sqlitedb: %s already exists", path)
	}
	src, err := os.Open(snapshot)
	if err != nil {
		return err
	}
	defer src.Close()
	tmp := path + ".installing"
	dst, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(dst, src)
	if err == nil {
		err = dst.Sync()
	}
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
		return fmt.Errorf("sqlitedb: install %s: %w", path, err)
	}
	return nil
}

// Retire renames the database and its -wal and -shm files to path.<tag>.
func (Files) Retire(_ context.Context, path, tag string) error {
	if _, err := os.Stat(path); err != nil {
		return nil
	}
	var errs []error
	for _, s := range suffixes {
		if err := os.Rename(path+s, path+"."+tag+s); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Remove deletes the database and its -wal and -shm files.
func (Files) Remove(_ context.Context, path string) error {
	var errs []error
	for _, s := range suffixes {
		if err := os.Remove(path + s); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
