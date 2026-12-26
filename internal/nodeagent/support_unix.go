//go:build unix

package nodeagent

const nodeTempDirEnv = "TMPDIR"

func hostedL3Supported() error { return nil }
