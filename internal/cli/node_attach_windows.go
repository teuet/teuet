package cli

import (
	"errors"
	"os"

	"github.com/teuet/teuet/internal/domain"
)

func acquireAttachInput(string, domain.ID) (*os.File, string, error) {
	return nil, "", errors.New("interactive node attach is not yet supported on Windows")
}

func openAttachTmuxWindow(domain.ID) error {
	return errors.New("tmux attach does not run on Windows")
}
