package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/nodeagent"
)

type l3AttentionConfig struct {
	Kind   domain.L3AttentionKind
	Member domain.ID
}

func parseL3AttentionArgs(args []string) (l3AttentionConfig, error) {
	p := newOptions("l3 attention")
	kind := p.String("kind", "", "attention kind: awaiting_approval or awaiting_input")
	member := p.String("member", "", "hosted L3 member ID (defaults to TEUET_HOST_L3_MEMBER)")
	if err := p.parse(args); err != nil {
		return l3AttentionConfig{}, err
	}
	k := domain.L3AttentionKind(strings.TrimSpace(*kind))
	if !k.Valid() {
		return l3AttentionConfig{}, errors.New("--kind must be awaiting_approval or awaiting_input")
	}
	m := domain.ID(strings.TrimSpace(*member))
	if m == "" {
		m = domain.ID(strings.TrimSpace(os.Getenv("TEUET_HOST_L3_MEMBER")))
	}
	return l3AttentionConfig{Kind: k, Member: m}, nil
}

// runL3Attention records a hosted L3 attention signal from a runtime notification hook
// (`teuet l3 attention --kind awaiting_approval|awaiting_input`) into the node-local state
// directory so the hosting node forwards it to L0 on its next heartbeat without ever
// answering the prompt (SPEC §7.8).
func runL3Attention(home string, cfg l3AttentionConfig, stdout io.Writer) error {
	member := cfg.Member
	if member == "" {
		if target, err := resolveTarget(home, targetOptions{}, domain.PrincipalL3); err == nil && target.profile.MemberID != "" {
			member = target.profile.MemberID
		}
	}
	if member == "" {
		return errors.New("l3 attention: --member or TEUET_HOST_L3_MEMBER is required")
	}
	stateDir := filepath.Join(home, stateName)
	if err := nodeagent.WriteL3Attention(stateDir, member, cfg.Kind); err != nil {
		return err
	}
	_, err := fmt.Fprintf(stdout, "l3 attention: recorded %s for %s\n", cfg.Kind, member)
	return err
}
