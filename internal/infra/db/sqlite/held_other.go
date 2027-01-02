//go:build !linux

package sqlite

// Held can't tell here: Winterflow's servers run on Linux.
func Held(string) (bool, error) { return false, nil }
