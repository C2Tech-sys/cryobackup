package ui

import (
	"testing"

	"github.com/c2tech-sys/cryobackup/internal/console/health"
	"github.com/c2tech-sys/cryobackup/internal/state"
)

// PL-M: the host-stall banner has its own chip label (not "CONDITION host_stalled") and no action.
func TestHostStalledBannerHasALabel(t *testing.T) {
	t.Parallel()
	if got := BannerLabel(health.BannerHostStalled); got != "HOST STALLED" {
		t.Fatalf("label %q", got)
	}
	for sev, class := range map[state.Severity]string{state.SeverityAlarm: ClassWarn, state.SeverityCritical: ClassCrit} {
		v := bannerView(state.Banner{ID: health.BannerHostStalled, Severity: sev, Text: "The host stalled 40 s at 2:00 AM CST (1 stall in 24 h)."})
		if v.Label != "HOST STALLED" || v.Class != class || v.Action != nil {
			t.Errorf("severity %v: view %+v action %+v", sev, v, v.Action)
		}
	}
}
