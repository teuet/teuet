package powershell

import (
	"encoding/base64"
	"encoding/binary"
	"syscall"
)

func UTF16LE(s string) []byte {
	words := syscall.StringToUTF16(s)
	words = words[:len(words)-1]
	raw := make([]byte, 0, len(words)*2)
	for _, word := range words {
		raw = binary.LittleEndian.AppendUint16(raw, word)
	}
	return raw
}

func Args(script string) []string {
	return []string{"-NoLogo", "-NoProfile", "-NonInteractive", "-EncodedCommand", base64.StdEncoding.EncodeToString(UTF16LE(script))}
}

// QueryArgs runs a script that assigns its reply to $result. Write it directly
// to the console stream so PowerShell cannot serialize it as CLIXML.
func QueryArgs(script string) []string {
	return Args(`
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
[Console]::OutputEncoding = [Text.UTF8Encoding]::new($false)
$result = ''
try {
` + script + `
    [Console]::Out.WriteLine()
    [Console]::Out.WriteLine('` + ResultPrefix + `' + $result)
} catch {
    [Console]::Error.WriteLine()
    [Console]::Error.WriteLine('` + errorPrefix + `' + ($_.Exception.Message -replace '[\r\n]+', ' '))
    exit 1
}
`)
}
