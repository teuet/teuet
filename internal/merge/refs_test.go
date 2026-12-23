package merge

import "testing"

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
