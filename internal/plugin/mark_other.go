//go:build !linux

package plugin

// EndMarked reports false: the environment of other processes cannot be read here.
func EndMarked(...string) bool { return false }

func recordMarkStart(string) {}

func endMarked(...string) (bool, bool) { return false, false }
