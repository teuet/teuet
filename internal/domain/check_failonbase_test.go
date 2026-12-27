package domain

import (
	"bytes"
	"encoding/json"
	"testing"
)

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
		{name: "removed kind is rejected", check: Check{Kind: "spot_check", Spec: "review"}, wantErr: true},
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

func TestLegacyCheckReadsAreIgnoredFromStorage(t *testing.T) {
	raw := []byte(`{"id":"legacy","kind":"probe","spec":"true","required":true,"reads":"../ignored","final":true}`)
	var check Check
	if err := json.Unmarshal(raw, &check); err != nil {
		t.Fatal(err)
	}
	if err := check.Validate(); err != nil || !check.Final {
		t.Fatalf("stored check = %+v, validation error = %v", check, err)
	}
	encoded, err := json.Marshal(check)
	if err != nil || bytes.Contains(encoded, []byte(`"reads"`)) {
		t.Fatalf("encoded check = %s, err = %v", encoded, err)
	}
	if err := DecodeJSON(raw, &check, RejectUnknownFields); err == nil {
		t.Fatal("strict API input accepted the removed field")
	}
}
