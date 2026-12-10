package cli

import (
	"fmt"

	"github.com/c2tech-sys/cryobackup/internal/console/config"
)

// checkHostStall is doctor's one line about the host-stall detector (PL-M). It reports the configured
// threshold and nothing more: the stall history lives in the memory of the running serve, which doctor
// does not read (doctor runs beside serve and changes nothing), so whether the host has stalled is
// NOT CHECKED here. The answer is the "host_stalled" banner on the console's pages.
func checkHostStall(cfg config.Config, report func(level, name, detail string)) {
	const name = "host stall"
	detail := fmt.Sprintf("the detector wakes every %d s and flags a wake more than %d s late (host_stall.threshold_s); its history is in serve's memory, so doctor cannot read it: look for the host_stalled banner on the console",
		config.HostStallIntervalS, cfg.HostStall.ThresholdS)
	if cfg.Fixtures {
		report("NOT CHECKED", name, "fixtures mode runs no detector")
		return
	}
	report("NOT CHECKED", name, detail)
}
