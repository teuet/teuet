package plugin

import (
	"slices"
	"strings"
	"testing"
)

func TestCheckOutputCleansCompleteLines(t *testing.T) {
	var lines []string
	output := boundedBuffer{
		limit: 256,
		check: &checkOutput{line: func(line string) { lines = append(lines, line) }},
	}
	for _, chunk := range []string{
		"waiting for the sandbox\nBearer abcdef",
		"ghijklmnopqrstuvwxyz\r\n",
		"-----BEGIN PRIVATE KEY-----\n",
		"pretend key body\n-----END PRIVATE KEY-----\n",
		strings.Repeat("x", 5000),
		"oversize line tail\ncheck process started\n",
	} {
		_, _ = output.Write([]byte(chunk))
	}
	if !output.cut {
		t.Fatal("fixture did not exceed the capture limit")
	}
	want := []string{"waiting for the sandbox", "[REDACTED]", "[REDACTED_KEY]", "check process started"}
	if !slices.Equal(lines, want) {
		t.Fatalf("reported lines = %q, want %q", lines, want)
	}
}
