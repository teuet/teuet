package kernel

import (
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

// An ordinary path or https address is a valid shared Git URL; a token is not.
func TestSharedGitURLRefusesOnlySecrets(t *testing.T) {
	for _, u := range []string{
		"/tmp/TestShared123/remote.git",
		"/home/someone/repos/app.git",
		"https://example.com/team/app.git",
		"ssh://git@example.com/team/app.git",
	} {
		if err := validateSharedGitTarget(domain.PublicationTarget{PublishTo: "git=" + u + "#main"}); err != nil {
			t.Errorf("%s refused: %v", u, err)
		}
	}
	token := "ghp_" + "abcdefghijklmnopqrstuvwxyz0123456789"
	if err := validateSharedGitTarget(domain.PublicationTarget{PublishTo: "git=https://example.com/" + token + "/app.git#main"}); err == nil {
		t.Error("a URL with a token was accepted")
	}
}
