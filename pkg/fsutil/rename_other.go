//go:build !linux

package fsutil

import "errors"

// renameNoReplace is for Linux, which is what releases are built for.
func renameNoReplace(string, string) error { return errors.ErrUnsupported }
