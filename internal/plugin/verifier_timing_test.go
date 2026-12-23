package plugin

import (
	"testing"

	"github.com/teuet/teuet/internal/domain"
)

func TestParseGoTestPackageDurations(t *testing.T) {
	textOut := `ok  	github.com/teuet/teuet/internal/domain	0.125s
FAIL	github.com/teuet/teuet/internal/kernel	4.500s
ok  	github.com/teuet/teuet/internal/store	(cached)
?   	github.com/teuet/teuet/cmd/teuet	[no test files]
ok  	github.com/teuet/teuet/internal/cli	1.200s	coverage: 72.1% of statements
`
	got := parseGoTestPackageDurations(textOut)
	want := map[string]int64{
		"github.com/teuet/teuet/internal/domain": 125,
		"github.com/teuet/teuet/internal/kernel": 4500,
		"github.com/teuet/teuet/internal/cli":    1200,
	}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for pkg, ms := range want {
		if got[pkg] != ms {
			t.Errorf("package %s = %d ms, want %d ms", pkg, got[pkg], ms)
		}
	}

	jsonOut := `{"Action":"pass","Package":"example.invalid/a","Test":"TestOne","Elapsed":0.1}
{"Action":"pass","Package":"example.invalid/a","Elapsed":0.35}
{"Action":"fail","Package":"example.invalid/b","Elapsed":2.1}
`
	gotJSON := parseGoTestPackageDurations(jsonOut)
	if gotJSON["example.invalid/a"] != 350 || gotJSON["example.invalid/b"] != 2100 || len(gotJSON) != 2 {
		t.Fatalf("json durations = %v, want a=350 b=2100", gotJSON)
	}
}

func TestCommandVerifierRecordsCheckAndPackageTimes(t *testing.T) {
	v := NewCommandVerifier(t.TempDir())
	res, err := v.Verify(t.Context(), VerifyRequest{
		RunID:          "run-1",
		LeaseEpoch:     1,
		DossierID:      "d-1",
		IntentRev:      1,
		DeliverySHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Check: domain.Check{
			ID:       "suite",
			Kind:     domain.CheckProbe,
			Spec:     `printf 'ok\texample.invalid/fast\t0.250s\nok\texample.invalid/slow\t3.500s\n'`,
			Required: true,
		},
	})
	if err != nil {
		t.Fatalf("Verify error: %v", err)
	}
	if res.Result != domain.VerificationPass {
		t.Fatalf("Result = %s, want pass", res.Result)
	}
	if res.DurationMs == nil || *res.DurationMs < 0 {
		t.Fatalf("DurationMs = %v, want non-nil >= 0", res.DurationMs)
	}
	if res.PackageDurations["example.invalid/fast"] != 250 || res.PackageDurations["example.invalid/slow"] != 3500 {
		t.Fatalf("PackageDurations = %v, want fast=250 slow=3500", res.PackageDurations)
	}
}

func TestCommandVerifierRedactsSecretsFromPackageLabels(t *testing.T) {
	v := NewCommandVerifier(t.TempDir())
	secret := "ghp_1234567890abcdefghij1234567890"
	res, err := v.Verify(t.Context(), VerifyRequest{
		RunID:          "run-secret",
		LeaseEpoch:     1,
		DossierID:      "d-1",
		IntentRev:      1,
		DeliverySHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Check: domain.Check{
			ID:       "suite",
			Kind:     domain.CheckProbe,
			Spec:     `printf 'ok\texample.invalid/` + secret + `/pkg\t0.500s\n'`,
			Required: true,
		},
	})
	if err != nil {
		t.Fatalf("Verify error: %v", err)
	}
	for pkg := range res.PackageDurations {
		if pkg == "example.invalid/"+secret+"/pkg" {
			t.Fatalf("unredacted secret survived in PackageDurations: %v", res.PackageDurations)
		}
	}
	if res.PackageDurations["example.invalid/[REDACTED]/pkg"] != 500 {
		t.Fatalf("PackageDurations = %v, want redacted label = 500", res.PackageDurations)
	}
}

func TestParseGoTestPackageDurationsRedactsJSONEscapedSecret(t *testing.T) {
	// Encode the underscore in a synthetic credential as \u005f so raw-stdout redaction
	// does not match before JSON decoding; the decoded Package label must still be redacted.
	escaped := `ghp\u005f1234567890abcdefghij1234567890`
	jsonOut := `{"Action":"pass","Package":"example.invalid/` + escaped + `/pkg","Elapsed":0.75}` + "\n"
	got := parseGoTestPackageDurations(jsonOut)
	for pkg := range got {
		if pkg == "example.invalid/ghp_1234567890abcdefghij1234567890/pkg" {
			t.Fatalf("unredacted decoded secret survived in PackageDurations: %v", got)
		}
	}
	if got["example.invalid/[REDACTED]/pkg"] != 750 || len(got) != 1 {
		t.Fatalf("PackageDurations = %v, want redacted label = 750", got)
	}
}
