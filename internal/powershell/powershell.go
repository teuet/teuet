// Package powershell builds non-interactive PowerShell commands and reads their replies.
package powershell

import (
	"errors"
	"fmt"
	"strings"
)

const ResultPrefix = "teuet-result: "
const errorPrefix = "teuet: "

func Result(stdout, stderr string, err error) (string, error) {
	if err != nil {
		if message, ok := reply(stderr, errorPrefix); ok {
			return "", fmt.Errorf("%w: %s", err, message)
		}
		return "", err
	}
	if value, ok := reply(stdout, ResultPrefix); ok {
		return value, nil
	}
	return "", errors.New("PowerShell returned no result")
}

func reply(output, prefix string) (string, bool) {
	for line := range strings.SplitSeq(output, "\n") {
		if value, ok := strings.CutPrefix(line, prefix); ok {
			return strings.TrimSpace(value), true
		}
	}
	return "", false
}
