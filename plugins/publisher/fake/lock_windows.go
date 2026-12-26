package main

import "errors"

func (store) lock() (func(), error) {
	return nil, errors.New("the fake publisher is not yet supported on Windows")
}
