//go:build !linux

package fsutil

import (
	"io/fs"
	"os"
	"path/filepath"
)

// SyncFS has all the files in dir on the disk.
func SyncFS(dir string) error {
	return filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		f, err := os.OpenFile(p, os.O_RDWR, 0)
		if err != nil {
			return err
		}
		defer f.Close()
		return f.Sync()
	})
}
