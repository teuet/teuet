//go:build !linux

package main

import (
	"fmt"
	"os"
)

func scopedWindows(_ []string) int {
	fmt.Fprintln(os.Stderr, "The scoped Windows test mode runs from Linux.")
	return 2
}
