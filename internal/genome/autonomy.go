package genome

import (
	"context"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/store"
)

// ReadAutonomyPolicy returns the autonomy policy and its policy_pack version label for the active
// pack (empty label) or a recorded version. The kernel's policy function reads this as input.
func ReadAutonomyPolicy(ctx context.Context, r store.Reader, label string) (string, domain.AutonomyPolicy, error) {
	gv, p, err := ReadPolicyPack(ctx, r, label)
	return gv.Label, p.Autonomy, err
}
