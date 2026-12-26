package nodeagent

import "errors"

func hostedL3Supported() error { return errors.New("The hosted supervisor does not run on Windows.") }
func upgradeSupported() error  { return errors.New("node upgrade is not yet supported on Windows") }
