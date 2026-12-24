package state

// Why an agent holds every scheduled backup (ADR 0042, device_presence.backups_blocked). These
// strings duplicate internal/api.BackupsBlocked, which this package may not import; a test in the
// console holds them together.
const (
	blockedJournal  = "journal"
	blockedStateDir = "state_dir"
	blockedRestic   = "restic"
	blockedRepoKey  = "repo_key"
)

// BackupsBlockedShort is the few words a state chip carries for code; "" for "". A code this
// console does not know reads as blocked backups, never as nothing.
func BackupsBlockedShort(code string) string {
	switch code {
	case "":
		return ""
	case blockedJournal:
		return "journal unusable"
	case blockedStateDir:
		return "state folder changed"
	case blockedRestic:
		return "restic not verified"
	case blockedRepoKey:
		return "no repository key"
	}
	return "backups blocked"
}

// BackupsBlockedWords is the one line every page, the admin API and the digest say for code: what is
// wrong and what to do on the device. "" for "". It is fixed text: the stored value is never quoted.
func BackupsBlockedWords(code string) string {
	const held = "No scheduled backup starts: "
	switch code {
	case "":
		return ""
	case blockedJournal:
		return held + "the agent cannot read or write its journal. On the device, check free disk space and disk health; the agent tries again by itself."
	case blockedStateDir:
		return held + "the owner or permissions of the agent state folder changed. On the device, find what changed them and restart the CryoBackup service; if it will not start, enroll again from an elevated prompt with --repair-acl."
	case blockedRestic:
		return held + "the restic program failed verification. On the device, check the antivirus quarantine, then reinstall the CryoBackup agent."
	case blockedRepoKey:
		return held + "there is no repository key, because enrollment did not finish or the customer holds the key. On the device, enroll again with the key escrowed in the console."
	}
	return held + "the agent gives a reason this console does not know. On the device, read the CryoBackup entries in the Event Log and agent.log, and update the console."
}
