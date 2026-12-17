package state

import "strings"

// bannerLabels are the chip labels of the console conditions, the one source of the board's strip,
// the System page and the alert mail (notify). A condition without an entry reads "CONDITION <id>".
var bannerLabels = map[string]string{
	"C00": "SELF-CHECKS NOT WIRED",
	"C01": "GATEWAY UNREACHABLE", "C02": "STORAGE PROBE FAILED", "C03": "EMAIL NOT DELIVERING", "C04": "AGENT API UNREACHABLE",
	"C05": "CERTIFICATE EXPIRING", "C06": "ALERTING STALLED", "C07": "MAINTENANCE WORKER DOWN", "C08": "NO ACTIVE DEVICES",
	"C09": "PARTIAL DATA", "C10": "LIVE UPDATES DISCONNECTED", "C11": "DATABASE NEEDS ATTENTION", "C12": "MASTER KEY UNAVAILABLE",
	"C13": "CLOCK SUSPECT", "C14": "DIGEST NOT SENT", "C15": "STORAGE QUOTA", "C16": "RELEASE MANIFEST REJECTED",
	"C17": "GATEWAY LOGIN NOT REMOVED", "C18": "NO ALERT RECIPIENT", "C19": "HEARTBEAT PING FAILING",
	"C20": "NO DIGEST RECIPIENT", "C21": "MAIL UNDELIVERED",
	// The "b" conditions say a check did not run.
	"C01b": "GATEWAY NOT CHECKED", "C02b": "STORAGE NOT CHECKED", "C03b": "EMAIL NOT CHECKED", "C04b": "AGENT API NOT CHECKED",
	"C05b": "CERTIFICATE NOT CHECKED", "C06b": "ALERTING NOT CHECKED", "C07b": "MAINTENANCE WORKER NOT CHECKED", "C12b": "MASTER KEY NOT CHECKED",
	"C14b": "DIGEST NOT SENDING", "C15b": "STORAGE QUOTA NOT CHECKED", "C16b": "RELEASE MANIFEST NOT CHECKED",
	"C17b": "GATEWAY LOGIN NOT CHECKED", "C19b": "HEARTBEAT NOT CHECKED",
	// The conditions of internal/console/health that have a word for an id.
	"host_stalled":         "HOST STALLED",
	"purge_not_finished":   "PURGE NOT FINISHED",
	"worker_mode_mismatch": "WORKER DRILL MODE MISMATCH",
	"worker_mode_unknown":  "WORKER MODE UNKNOWN",
}

// BannerLabel is the chip label of a banner id, upper case ("GATEWAY UNREACHABLE"); "CONDITION <id>"
// for an id without one.
func BannerLabel(id string) string {
	if l, ok := bannerLabels[id]; ok {
		return l
	}
	return "CONDITION " + id
}

// bannerAcronyms are the words BannerTitle keeps in capitals.
var bannerAcronyms = map[string]bool{"API": true}

// BannerTitle is the label in sentence case ("Gateway unreachable"), for a mail line. An id without
// a label reads "Condition <id>", the id as it is.
func BannerTitle(id string) string {
	l, ok := bannerLabels[id]
	if !ok {
		return "Condition " + id
	}
	words := strings.Fields(strings.ToLower(l))
	for i, w := range words {
		if bannerAcronyms[strings.ToUpper(w)] {
			words[i] = strings.ToUpper(w)
		}
	}
	if len(words) > 0 && !bannerAcronyms[words[0]] {
		words[0] = strings.ToUpper(words[0][:1]) + words[0][1:]
	}
	return strings.Join(words, " ")
}
