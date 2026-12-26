package nodeagent

import (
	"context"
	"errors"
	"os/exec"
)

const nodeTempDirEnv = "TMP"

func hostedL3Supported() error { return errors.New("The hosted supervisor does not run on Windows.") }

func isolateHostedChild(*exec.Cmd) {}

func stopHostedGroup(context.Context, int) error { return hostedL3Supported() }
