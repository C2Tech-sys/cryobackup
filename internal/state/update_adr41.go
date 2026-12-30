package state

import "strconv"

// The words of an agent's self-update state (ADR 0041 decision 6), shared by the Releases page,
// the device page and the daily digest so the three never word a state differently. The codes
// are internal/api's UpdateState and UpdateReason (the agent's wire vocabulary) plus the
// console's own "not_seen"; the state package does not import internal/api, so
// update_adr41_test.go holds the two lists equal.

// Update state codes the engine and the digest read.
const (
	UpdateStateNotSeen    = "not_seen"
	UpdateStateFailed     = "failed"
	UpdateStateRolledBack = "rolled_back"
)

// updateStates is every update state, in the order an update moves through them, "not seen"
// first: the columns of the Releases page and the keys of the admin API's per-state counts.
var updateStates = []string{UpdateStateNotSeen, "pending", "waiting", "downloading", "verifying", "installing", "updated",
	UpdateStateFailed, UpdateStateRolledBack}

// UpdateStates returns every update state code in order (a copy).
func UpdateStates() []string { return append([]string(nil), updateStates...) }

// updateStateWords is the label of each update state.
var updateStateWords = map[string]string{
	UpdateStateNotSeen:    "Not seen",
	"pending":             "Pending",
	"waiting":             "Waiting",
	"downloading":         "Downloading",
	"verifying":           "Verifying",
	"installing":          "Installing",
	"updated":             "Updated",
	UpdateStateFailed:     "Failed",
	UpdateStateRolledBack: "Rolled back",
}

// updateReasonWords says in words why an update waits, failed or rolled back: what a person
// reads, never the code alone.
var updateReasonWords = map[string]string{
	// waiting
	"busy":          "a backup, restore or forget is running; the update starts when it ends",
	"window":        "outside the policy's update window",
	"before_backup": "a scheduled backup is due within 30 minutes",
	// failed or rolled back
	"download_failed":      "the download failed after its retries",
	"size_mismatch":        "the downloaded MSI is not the size its manifest states",
	"hash_mismatch":        "the downloaded MSI is not the file that was signed (its SHA-256 differs)",
	"unknown_key":          "the release is signed with a key this agent does not trust",
	"signature_invalid":    "the release signature does not verify",
	"manifest_invalid":     "the release manifest is not valid",
	"authenticode_invalid": "the MSI's Authenticode signature does not verify",
	"publisher_mismatch":   "the MSI is signed by another publisher than the one built into the agent",
	"downgrade_refused":    "the release is not newer than the agent that runs",
	"unsupported_os":       "this Windows build is older than the release requires",
	"disk_full":            "there is not enough disk space for the update and its rollback copy",
	"install_failed":       "Windows Installer could not install it",
	"not_confirmed":        "the new version never checked in, so it was removed and the previous version reinstalled",
	"internal":             "an internal error in the agent; the agent's log has the detail",
	// the update_agent command's failure (internal/agent/commands ReasonSelfUpdateOff)
	"self_update_off": "this agent was built without a release key; update it with your RMM",
}

// UpdateStateWord is the label of an update state ("Rolled back"); an unknown code is shown as
// it came, so a state added later is never hidden.
func UpdateStateWord(code string) string {
	if w, ok := updateStateWords[code]; ok {
		return w
	}
	return code
}

// UpdateReasonWords is the reason of a waiting, failed or rolled-back update in words, "" for
// no reason. An unknown code reads "reason <code>", so it is still shown.
func UpdateReasonWords(code string) string {
	if code == "" {
		return ""
	}
	if w, ok := updateReasonWords[code]; ok {
		return w
	}
	return "reason " + code
}

// UpdateReasonWordsExit is UpdateReasonWords with msiexec's exit code after install_failed
// ("Windows Installer could not install it (exit code 1603)").
func UpdateReasonWordsExit(code string, exit *int) string {
	w := UpdateReasonWords(code)
	if code == "install_failed" && exit != nil {
		w += " (exit code " + strconv.Itoa(*exit) + ")"
	}
	return w
}

// UpdateCopyLost reports whether a failed update state (reason internal) is about the version the
// device already runs. That is no failed attempt: the agent runs that version, but the signed MSI it would roll
// back to is not on the device, so it cannot take another update (the agent reports it at its
// hourly check; the wire has no reason of its own for it, which an older console would refuse).
func UpdateCopyLost(stateCode, reason, target, running string) bool {
	return stateCode == UpdateStateFailed && reason == "internal" && target != "" && target == running
}

// UpdateCopyLostWords says what UpdateCopyLost means and what to do, after the name of the version.
const UpdateCopyLostWords = "runs, but its rollback copy (the signed MSI) is missing on the device, so it cannot take another update; run the RMM installer once on it"

// UpdateNeedsAttention reports whether an update state is one the operator is told about in the
// daily digest (ADR 0041 decision 6): failed or rolled back. Both leave a working agent behind,
// so neither is an e-mail alarm.
func UpdateNeedsAttention(code string) bool {
	return code == UpdateStateFailed || code == UpdateStateRolledBack
}
