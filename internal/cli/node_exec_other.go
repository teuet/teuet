//go:build !unix

package cli

// The service manager restarts the node with the installed binary.
func replaceNodeProcess(string) error { return nil }
