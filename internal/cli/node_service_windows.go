package cli

import (
	"errors"
	"io"
)

func runPlatformService(cfg nodeServiceConfig, _ serviceSpec, _ io.Writer) error {
	if cfg.HostL3 {
		return errors.New("The hosted supervisor does not run on Windows.")
	}
	return errors.New("node service is not yet supported on Windows")
}
