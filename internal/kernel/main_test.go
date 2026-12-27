package kernel

import (
	"os"
	"testing"

	"github.com/teuet/teuet/internal/testutil/testcmd"
)

func TestMain(m *testing.M) {
	testcmd.IsolateGitConfig()
	os.Exit(m.Run())
}
