package audit

import (
	"testing"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

func TestSlowMergeCheckNamesQueuedWait(t *testing.T) {
	for _, tc := range []struct {
		detail *domain.WaitDetail
		want   string
	}{
		{nil, "Waiting for a free check place."},
		{&domain.WaitDetail{Token: domain.MergeBusyPrefix, Ref: "prior"}, "Waiting for the target branch, in use by item prior."},
	} {
		got := mergeCheckStatus(mergeCheck{}, domain.DossierWait{Detail: tc.detail}, time.Time{})
		if got != tc.want {
			t.Errorf("status = %q, want %q", got, tc.want)
		}
	}
}
