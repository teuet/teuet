package domain

import "testing"

func TestCheckFailOnBaseValidate(t *testing.T) {
	for _, tc := range []struct {
		name    string
		check   Check
		wantErr bool
	}{
		{name: "probe with fail_on_base is valid", check: Check{Kind: CheckProbe, Spec: "go test ./...", Required: true, FailOnBase: true}},
		{name: "probe without fail_on_base is unchanged", check: Check{Kind: CheckProbe, Spec: "go test ./...", Required: true}},
		{name: "human with fail_on_base is rejected", check: Check{Kind: CheckHuman, Spec: "review", FailOnBase: true}, wantErr: true},
		{name: "mutation with fail_on_base is rejected", check: Check{Kind: CheckMutation, Spec: `{"command":"go test","assertion":"x"}`, FailOnBase: true}, wantErr: true},
		{name: "spot_check with fail_on_base is rejected", check: Check{Kind: CheckSpotCheck, Spec: "review", FailOnBase: true}, wantErr: true},
		{name: "human without fail_on_base is unchanged", check: Check{Kind: CheckHuman, Spec: "review"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.check.Validate()
			if tc.wantErr != (err != nil) {
				t.Fatalf("Validate() error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}
