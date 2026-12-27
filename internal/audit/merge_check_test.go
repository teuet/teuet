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
		{&domain.WaitDetail{Token: domain.HeldStackWait, Ref: "batch-lead"}, "Waiting for item batch-lead in the check together."},
	} {
		got := mergeCheckStatus(mergeCheck{}, domain.Run{}, domain.DossierWait{Detail: tc.detail}, time.Time{})
		if got != tc.want {
			t.Errorf("status = %q, want %q", got, tc.want)
		}
	}
}
