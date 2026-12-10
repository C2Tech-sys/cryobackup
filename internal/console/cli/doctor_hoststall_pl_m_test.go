package cli

import (
	"strings"
	"testing"

	"github.com/c2tech-sys/cryobackup/internal/console/config"
)

// PL-M: doctor reports the configured threshold of the host-stall detector and says it did not look at the
// stall history, which lives in serve's memory. It never claims OK.
func TestDoctorHostStallLineReportsThresholdAndIsNotChecked(t *testing.T) {
	cfg := config.Default()
	cfg.HostStall.ThresholdS = 45
	var level, name, detail string
	checkHostStall(cfg, func(l, n, d string) { level, name, detail = l, n, d })
	if level != "NOT CHECKED" || name != "host stall" {
		t.Fatalf("line %q %q, want NOT CHECKED host stall", level, name)
	}
	for _, want := range []string{"more than 45 s late", "host_stall.threshold_s", "serve's memory", "host_stalled banner"} {
		if !strings.Contains(detail, want) {
			t.Errorf("detail lacks %q: %s", want, detail)
		}
	}
	cfg.Fixtures = true
	checkHostStall(cfg, func(l, n, d string) { level, detail = l, d })
	if level != "NOT CHECKED" || !strings.Contains(detail, "fixtures mode") {
		t.Fatalf("fixtures: %q %q", level, detail)
	}
}
