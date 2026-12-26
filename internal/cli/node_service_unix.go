//go:build unix

package cli

import (
	"fmt"
	"io"
	"runtime"
)

func runPlatformService(cfg nodeServiceConfig, spec serviceSpec, stdout io.Writer) error {
	switch runtime.GOOS {
	case "linux":
		return runSystemdService(cfg.Action, spec, stdout)
	case "darwin":
		return runLaunchdService(cfg.Action, spec, stdout)
	default:
		return fmt.Errorf("teuet node service is not supported on %s", runtime.GOOS)
	}
}
