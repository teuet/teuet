package merge

import (
	"fmt"
	"strings"
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func TestIsFleetBranch(t *testing.T) {
	cases := []struct {
		ref  string
		want bool
	}{
		{ref: "fleet/d1/r1", want: true},
		{ref: "refs/heads/fleet/d1/r1", want: true},
		{ref: "refs/heads/fleet/", want: true},
		{ref: "refs/heads/main", want: false},
		{ref: "main", want: false},
		{ref: "refs/heads/fleeting", want: false},
		{ref: "refs/heads/release/1", want: false},
		{ref: "", want: false},
	}
	for _, tc := range cases {
		if got := IsFleetBranch(tc.ref); got != tc.want {
			t.Errorf("IsFleetBranch(%q) = %v, want %v", tc.ref, got, tc.want)
		}
	}
}

func TestPlanBatches(t *testing.T) {
	p := NewPlanner()
	repo := domain.ID("repo-1")
	target := "refs/heads/main"
	one := cand("d1", 1)
	two := cand("d2", 2)
	three := cand("d3", 3)
	four := cand("d4", 4)
	five := cand("d5", 5)
	six := cand("d6", 6)

	other := cand("other", 7)
	other.TargetRef = "refs/heads/release"
	bareFleet := cand("bare", 8)
	bareFleet.Branch = "fleet/bare/r1"
	dup := cand("d1", 9)
	dup.IntentRev = 2
	protected := cand("prot", 10)
	protected.Branch = "refs/heads/main"
	emptyOID := cand("empty", 11)
	emptyOID.CommitOID = ""
	upper := cand("upper", 12)
	upper.CommitOID = strings.Repeat("A", 40)
	unsafe := cand("unsafe", 13)
	unsafe.Branch = "refs/heads/fleet/has space"

	in := []Candidate{one, two, three, four, five, six, other, bareFleet, dup, protected, emptyOID, upper, unsafe}

	t.Run("preserves order and clamps batch size", func(t *testing.T) {
		got := p.PlanBatches(repo, target, in, 0)
		if len(got) != 2 {
			t.Fatalf("batches = %d, want 2 (4+3)", len(got))
		}
		if ids(got[0].Candidates) != "d1,d2,d3,d4" || ids(got[1].Candidates) != "d5,d6,bare" {
			t.Fatalf("batch ids = %s | %s", ids(got[0].Candidates), ids(got[1].Candidates))
		}
		if got[0].RepoID != repo || got[0].TargetRef != target || got[1].TargetRef != target {
			t.Fatalf("batch identity = %+v %+v", got[0], got[1])
		}
		if got[1].Candidates[2].Branch != "fleet/bare/r1" || got[1].Candidates[2].TargetRef != target {
			t.Fatalf("bare fleet candidate was not kept: %+v", got[1].Candidates[2])
		}
		for _, b := range got {
			if len(b.Candidates) > DefaultBatchSize {
				t.Fatalf("batch larger than %d", DefaultBatchSize)
			}
		}
	})

	t.Run("explicit limits", func(t *testing.T) {
		limits := []struct {
			max  int
			want string
		}{
			{max: -1, want: "4,3"},
			{max: 1, want: "1,1,1,1,1,1,1"},
			{max: 3, want: "3,3,1"},
			{max: 4, want: "4,3"},
			{max: 100, want: "4,3"},
		}
		for _, tc := range limits {
			got := p.PlanBatches(repo, target, in, tc.max)
			var sizes []string
			for _, b := range got {
				sizes = append(sizes, fmt.Sprint(len(b.Candidates)))
			}
			if strings.Join(sizes, ",") != tc.want {
				t.Fatalf("max %d sizes = %s, want %s", tc.max, strings.Join(sizes, ","), tc.want)
			}
		}
	})

	t.Run("copies do not alias the input", func(t *testing.T) {
		src := []Candidate{one, two}
		got := p.PlanBatches(repo, target, src, 4)
		src[0].CommitOID = oidN(99)
		if got[0].Candidates[0].CommitOID != oidN(1) {
			t.Fatal("batch aliases the input slice")
		}
		got[0].Candidates[0].CommitOID = oidN(98)
		if src[0].CommitOID != oidN(99) {
			t.Fatal("input aliases the batch")
		}
	})

	t.Run("refuses fleet and unsafe targets", func(t *testing.T) {
		for _, ref := range []string{"", "fleet/queue", "refs/heads/fleet/queue", "refs/heads/main\n", "-main", "refs/heads/a..b", "refs/heads/main.lock"} {
			if got := p.PlanBatches(repo, ref, []Candidate{one}, 4); got != nil {
				t.Fatalf("target %q produced %#v", ref, got)
			}
		}
	})

	t.Run("empty input", func(t *testing.T) {
		if got := p.PlanBatches(repo, target, nil, 4); got != nil {
			t.Fatalf("nil input produced %#v", got)
		}
	})
}

func TestBisect(t *testing.T) {
	p := NewPlanner()
	cases := []struct {
		name        string
		n           int
		left, right int
	}{
		{name: "empty", n: 0, left: 0, right: 0},
		{name: "singleton", n: 1, left: 0, right: 1},
		{name: "pair", n: 2, left: 1, right: 1},
		{name: "triple", n: 3, left: 1, right: 2},
		{name: "quad", n: 4, left: 2, right: 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var cs []Candidate
			for i := 1; i <= tc.n; i++ {
				cs = append(cs, cand(fmt.Sprintf("d%d", i), i))
			}
			batch := Batch{RepoID: "repo-1", TargetRef: "refs/heads/main", Candidates: cs}
			left, right := p.Bisect(batch)
			if len(left.Candidates) != tc.left || len(right.Candidates) != tc.right {
				t.Fatalf("split %d/%d, want %d/%d", len(left.Candidates), len(right.Candidates), tc.left, tc.right)
			}
			if left.RepoID != batch.RepoID || right.TargetRef != batch.TargetRef {
				t.Fatalf("halves lost identity: %+v %+v", left, right)
			}
			joined := append(append([]Candidate{}, left.Candidates...), right.Candidates...)
			if ids(joined) != ids(cs) {
				t.Fatalf("bisect dropped or reordered: %s", ids(joined))
			}
			before := append([]Candidate{}, cs...)
			if len(left.Candidates) > 0 {
				left.Candidates[0].CommitOID = oidN(50)
			}
			if len(right.Candidates) > 0 {
				right.Candidates[0].CommitOID = oidN(51)
			}
			for i := range before {
				if cs[i].CommitOID != before[i].CommitOID {
					t.Fatal("bisect aliases the input batch")
				}
			}
		})
	}
}

func TestPlannerDeterministic(t *testing.T) {
	p := NewPlanner()
	in := []Candidate{cand("d3", 3), cand("d1", 1), cand("d2", 2)}
	a := p.PlanBatches("repo-1", "refs/heads/main", in, 2)
	b := p.PlanBatches("repo-1", "refs/heads/main", in, 2)
	if len(a) != len(b) {
		t.Fatalf("lengths %d and %d", len(a), len(b))
	}
	for i := range a {
		if a[i].RepoID != b[i].RepoID || a[i].TargetRef != b[i].TargetRef || ids(a[i].Candidates) != ids(b[i].Candidates) {
			t.Fatalf("batch %d differs: %+v vs %+v", i, a[i], b[i])
		}
		for j := range a[i].Candidates {
			if a[i].Candidates[j] != b[i].Candidates[j] {
				t.Fatalf("candidate %d/%d differs", i, j)
			}
		}
	}
	if ids(a[0].Candidates) != "d3,d1" || ids(a[1].Candidates) != "d2" {
		t.Fatalf("planner sorted the caller order: %s %s", ids(a[0].Candidates), ids(a[1].Candidates))
	}
}
