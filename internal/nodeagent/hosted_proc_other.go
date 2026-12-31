//go:build !linux && !darwin

package nodeagent

import "context"

func inspectProcessTree(context.Context, int) *hostedProcesses { return nil }

func inspectPIDs(context.Context, []int) *hostedProcesses { return nil }

func processStartToken(context.Context, int) (string, bool) { return "", false }
