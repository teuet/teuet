package integration

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
	"github.com/teuet/teuet/internal/kernel"
	"github.com/teuet/teuet/internal/store"
)

func TestCheckedDeliveriesRebaseInPlace(t *testing.T) {
	t.Parallel()
	x := newSharedGitFixture(t, true)
	// Switch the remote between the fence and the push without a second checkout.
	gitIn(t, x.alice, "pull", "--ff-only", "origin", "main")
	writeTestFile(t, filepath.Join(x.alice, "function.go"), "package example\n\nfunc Old() int { return 1 }\n")
	gitIn(t, x.alice, "add", "function.go")
	gitIn(t, x.alice, "commit", "-m", "add old function")
	gitIn(t, x.alice, "push", "origin", "main")
	base := gitIn(t, x.bare, "rev-parse", "refs/heads/main")
	type change struct {
		file, body, check string
	}
	var changes []change
	for i := range 5 {
		changes = append(changes, change{file: fmt.Sprintf("item-%d.txt", i), body: "delivered\n"})
	}
	changes = append(changes,
		change{"shared.txt", "first change\n", ""},
		change{"shared.txt", "second change\n", ""},
		change{"function.go", "package example\n\nfunc New() int { return 1 }\n", "grep -q 'func New' function.go"},
		change{"caller.go", "package example\n\nvar value = Old()\n", "grep -q 'func Old' function.go"},
	)
	var items []domain.Dossier
	marker := filepath.Join(t.TempDir(), "checks")
	for i, c := range changes {
		command := fmt.Sprintf("printf 'check-%d\\n' >> %q", i, marker)
		if c.check != "" {
			command += " && " + c.check
		}
		d, _ := x.deliverItemWithCheck(fmt.Sprintf("Deliver change %d", i), x.nodeA, x.alice, base, c.file, c.body, command, func() {})
		items = append(items, d)
	}

	for _, i := range []int{0, 1, 2, 3, 4, 5, 7, 8, 6} {
		item := items[i]
		x.firstForMerge(item.ID)
		moves := 1
		if i == 0 {
			moves = 5 // Exercise repeated stale fences.
		}
		client := &movingTargetClient{
			kernelClient: kernelClient{f: x.f, node: nodePrincipal(x.nodeA.ID)},
			move: func(attempt int) {
				if attempt <= moves {
					parent := gitIn(t, x.bare, "rev-parse", "refs/heads/main")
					tip := gitIn(t, x.bare, "commit-tree", parent+"^{tree}", "-p", parent, "-m", "advance branch")
					gitIn(t, x.bare, "update-ref", "refs/heads/main", tip, parent)
				}
			},
		}
		x.runMergeOn(x.nodeA, x.alice, client)
		if i == 6 {
			equal(t, "conflicting delivery state", x.f.dossier(item.ID).State, domain.DossierRunning)
			continue
		}
		equal(t, "publish attempts", client.attempts, moves+1)
		equal(t, "landed delivery state", x.f.dossier(item.ID).State, domain.DossierConfirmed)
	}
	lines, err := os.ReadFile(marker)
	check(t, err)
	var want []string
	for i := range items {
		want = append(want, fmt.Sprintf("check-%d", i))
	}
	equal(t, "each command runs on its own delivery once", strings.Join(strings.Fields(string(lines)), " "), strings.Join(want, " "))
	equal(t, "first edit survives", gitIn(t, x.bare, "show", "main:shared.txt"), "first change")
	equal(t, "rename lands", gitIn(t, x.bare, "show", "main:function.go"), strings.TrimSpace(changes[7].body))
	equal(t, "old caller also lands", gitIn(t, x.bare, "show", "main:caller.go"), strings.TrimSpace(changes[8].body))
	x.f.view(func(r store.Reader) error {
		for i, item := range items {
			d, err := r.Dossier(t.Context(), item.ID)
			if err != nil {
				return err
			}
			wantState := domain.DossierConfirmed
			if i == 6 {
				wantState = domain.DossierRunning
			}
			equal(t, fmt.Sprintf("delivery %d final state", i), d.State, wantState)
			runs, err := r.Runs(t.Context(), &item.ID)
			if err != nil {
				return err
			}
			for _, role := range []domain.RunRole{domain.RunVerifier, domain.RunReviewer, domain.RunMerge} {
				count := 0
				for _, run := range runs {
					if run.Role == role {
						count++
					}
				}
				equal(t, fmt.Sprintf("delivery %d %s runs", i, role), count, 1)
			}
		}
		return nil
	})
	if !slices.ContainsFunc(x.f.audit(), func(row domain.AuditRow) bool {
		return row.DossierID != nil && *row.DossierID == items[6].ID && row.Detail.ReasonCode == "merge_conflict" &&
			slices.ContainsFunc(row.Detail.Changes, func(change domain.FieldChange) bool {
				return strings.Contains(string(change.After), "shared.txt")
			})
	}) {
		t.Fatal("missing conflicting file in rework evidence")
	}
}

func (x *sharedGitFixture) firstForMerge(id domain.ID) {
	x.t.Helper()
	_, err := x.f.l0.SetFirst(x.f.ctx(), owner, id, domain.Setting{})
	check(x.t, err)
}

type movingTargetClient struct {
	kernelClient
	move     func(int)
	attempts int
}

func (c *movingTargetClient) CheckSideEffect(ctx context.Context, req kernel.CheckSideEffectRequest) (kernel.CheckSideEffectResult, error) {
	result, err := c.kernelClient.CheckSideEffect(ctx, req)
	if err == nil && result.Allowed && req.Publish != nil && c.move != nil {
		c.attempts++
		c.move(c.attempts)
	}
	return result, err
}

type turnCheckingClient struct {
	kernelClient
	onCheckSideEffect func(context.Context)
}

func (c *turnCheckingClient) CheckSideEffect(ctx context.Context, req kernel.CheckSideEffectRequest) (kernel.CheckSideEffectResult, error) {
	if c.onCheckSideEffect != nil {
		c.onCheckSideEffect(ctx)
	}
	return c.kernelClient.CheckSideEffect(ctx, req)
}
