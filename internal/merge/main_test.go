package merge

import (
	"os"
	"slices"
	"strconv"
	"testing"

	"github.com/teuet/teuet/internal/testutil/testcmd"
)

func TestMain(m *testing.M) {
	if state := os.Getenv("TEUET_TEST_FAKE_GIT_STATE"); state != "" {
		runFakeGitHelper(state)
	}
	testcmd.IsolateGitConfig()
	os.Exit(m.Run())
}

func runFakeGitHelper(state string) {
	only := os.Getenv("TEUET_TEST_FAKE_GIT_ONLY")
	if only == "" || slices.Contains(os.Args[1:], only) {
		fails, _ := strconv.Atoi(os.Getenv("TEUET_TEST_FAKE_GIT_FAILS"))
		code, err := strconv.Atoi(os.Getenv("TEUET_TEST_FAKE_GIT_CODE"))
		if err != nil {
			status := uint32(0xc0000142)
			code = int(status)
		}
		data, _ := os.ReadFile(state)
		attempt := len(data) + 1
		_ = os.WriteFile(state, append(data, 'x'), 0o600)
		if attempt <= fails {
			if msg := os.Getenv("TEUET_TEST_FAKE_GIT_STDERR"); msg != "" {
				_, _ = os.Stderr.WriteString(msg)
			}
			os.Exit(code)
		}
	}
	execRealGit(os.Getenv("TEUET_TEST_REAL_GIT"), os.Args[1:])
}
