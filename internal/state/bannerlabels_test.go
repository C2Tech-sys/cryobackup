package state

import "testing"

// The labels are what the board's strip, the System page and the alert mail show. The table is the
// one the console showed before the map moved here (internal/console/ui): a change to a label is
// a change to every page, and fails here first.
func TestBannerLabelsAreTheBoardsOwn(t *testing.T) {
	want := map[string]string{
		"C00": "SELF-CHECKS NOT WIRED",
		"C01": "GATEWAY UNREACHABLE", "C02": "STORAGE PROBE FAILED", "C03": "EMAIL NOT DELIVERING", "C04": "AGENT API UNREACHABLE",
		"C05": "CERTIFICATE EXPIRING", "C06": "ALERTING STALLED", "C07": "MAINTENANCE WORKER DOWN", "C08": "NO ACTIVE DEVICES",
		"C09": "PARTIAL DATA", "C10": "LIVE UPDATES DISCONNECTED", "C11": "DATABASE NEEDS ATTENTION", "C12": "MASTER KEY UNAVAILABLE",
		"C13": "CLOCK SUSPECT", "C14": "DIGEST NOT SENT", "C15": "STORAGE QUOTA", "C16": "RELEASE MANIFEST REJECTED",
		"C17": "GATEWAY LOGIN NOT REMOVED", "C18": "NO ALERT RECIPIENT", "C19": "HEARTBEAT PING FAILING",
		"C20": "NO DIGEST RECIPIENT", "C21": "MAIL UNDELIVERED",
		"C01b": "GATEWAY NOT CHECKED", "C02b": "STORAGE NOT CHECKED", "C03b": "EMAIL NOT CHECKED", "C04b": "AGENT API NOT CHECKED",
		"C05b": "CERTIFICATE NOT CHECKED", "C06b": "ALERTING NOT CHECKED", "C07b": "MAINTENANCE WORKER NOT CHECKED",
		"C12b": "MASTER KEY NOT CHECKED", "C14b": "DIGEST NOT SENDING", "C15b": "STORAGE QUOTA NOT CHECKED",
		"C16b": "RELEASE MANIFEST NOT CHECKED", "C17b": "GATEWAY LOGIN NOT CHECKED", "C19b": "HEARTBEAT NOT CHECKED",
		"host_stalled": "HOST STALLED", "purge_not_finished": "PURGE NOT FINISHED",
		"worker_mode_mismatch": "WORKER DRILL MODE MISMATCH", "worker_mode_unknown": "WORKER MODE UNKNOWN",
		"C99": "CONDITION C99", "": "CONDITION ",
	}
	for id, label := range want {
		if got := BannerLabel(id); got != label {
			t.Errorf("BannerLabel(%q) = %q, want %q", id, got, label)
		}
	}
	if len(bannerLabels) != len(want)-2 {
		t.Errorf("%d labels, the table of the board has %d", len(bannerLabels), len(want)-2)
	}
}

func TestBannerTitleIsSentenceCase(t *testing.T) {
	for id, want := range map[string]string{
		"C01": "Gateway unreachable", "C04": "Agent API unreachable", "C04b": "Agent API not checked", "C00": "Self-checks not wired",
		"worker_mode_mismatch": "Worker drill mode mismatch", "C99": "Condition C99", "new_banner": "Condition new_banner",
	} {
		if got := BannerTitle(id); got != want {
			t.Errorf("BannerTitle(%q) = %q, want %q", id, got, want)
		}
	}
}
