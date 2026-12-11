package ui

import "github.com/c2tech-sys/cryobackup/internal/console/health"

// The banner of the host-stall detector (health.BannerHostStalled, health.HostWatch; PL-M): a warning
// for one or two stalls in 24 h, critical from the third. It has no action: the fix is at the
// hypervisor or VPS provider.
func init() { bannerLabels[health.BannerHostStalled] = "HOST STALLED" }
