//go:build unix

package cli

import (
	"fmt"
	"io"
	"os"
	"runtime"
)

func serviceRestartCommand(spec serviceSpec) string {
	var path, command string
	var err error
	switch runtime.GOOS {
	case "linux":
		path, err = nodeServiceUnitPath(spec.Name)
		command = "systemctl --user restart " + spec.Name + ".service"
	case "darwin":
		path, err = nodeServicePlistPath(spec.Name)
		// KeepAlive starts the replacement after the running node drains.
		command = fmt.Sprintf("launchctl kill SIGTERM gui/%d/%s", os.Getuid(), launchdLabel(spec.Name))
	}
	if err == nil {
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			return command
		}
	}
	return ""
}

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
