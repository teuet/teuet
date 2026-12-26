//go:build unix

package main

import (
	"os/signal"
	"syscall"
)

func ignoreDoSignals() { signal.Ignore(syscall.SIGHUP, syscall.SIGPIPE) }

func nodeProcessIO() (func(), error) { return func() {}, nil }
