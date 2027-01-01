package fsutil

import (
	"os"

	"golang.org/x/sys/unix"
)

// SyncFS has all that was written to dir's filesystem on the disk: one call
// for a folder of many files, where syncing each takes minutes on an SD card.
func SyncFS(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return unix.Syncfs(int(d.Fd()))
}
