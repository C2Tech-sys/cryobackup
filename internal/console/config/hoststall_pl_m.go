package config

// The host-stall detector (PL-M). The console's own host (a VM or VPS) can stop scheduling it for tens
// of seconds at a time; from inside, every timer then simply fires late, and agents see upload errors
// while the console says nothing. serve therefore wakes on a short fixed interval, measures how late the
// wake came, and raises a banner when it was later than HostStall.ThresholdS (health.HostWatch).

// HostStallIntervalS is how often the detector wakes. It is not configurable: the threshold is the knob.
const HostStallIntervalS = 5

// HostStallMinThresholdS is the smallest accepted host_stall.threshold_s: twice the wake interval, so a
// wake that is merely a little late under load is never a stall.
const HostStallMinThresholdS = 2 * HostStallIntervalS

// HostStallMaxThresholdS is the largest accepted host_stall.threshold_s (one hour): above it a stall
// long enough to matter could never be seen.
const HostStallMaxThresholdS = 3600

// DefaultHostStallThresholdS is the default host_stall.threshold_s. A VM measured freezing for 20 to 80
// seconds at a time is seen; scheduling noise is not.
const DefaultHostStallThresholdS = 30

// HostStall configures the host-stall detector (serve and its drill mode; fixtures mode has no real
// clock to watch and does not run it). ThresholdS is how many seconds later than expected a wake must
// come before it is recorded as a stall: default 30, from 10 (twice the 5 s wake interval) to 3600.
// A stall shows as the banner "host_stalled" (a warning; critical from the third stall in 24 h) and as
// one WARN log line. CRYO_HOST_STALL_THRESHOLD_S overrides it.
type HostStall struct {
	ThresholdS int `json:"threshold_s"`
}
