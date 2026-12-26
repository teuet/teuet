package merge

import (
	"testing"

	"github.com/teuet/teuet/internal/testutil/testcmd"
)

func TestMain(m *testing.M) {
	testcmd.IsolateGitConfig()
	m.Run()
}
