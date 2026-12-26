package main

import (
	"golang.org/x/sys/windows"
	"os"
	"strings"
)

func ignoreDoSignals() {}

func nodeProcessIO() (func(), error) {
	path := os.Getenv("TEUET_SERVICE_STOP")
	if path == "" {
		return func() {}, nil
	}
	name, err := windows.UTF16PtrFromString(path + ".running")
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_ALWAYS, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, err
	}
	log, err := os.OpenFile(strings.TrimSuffix(path, ".stop"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		windows.CloseHandle(h)
		return nil, err
	}
	os.Stdout, os.Stderr = log, log
	return func() {
		log.Close()
		windows.CloseHandle(h)
	}, nil
}
