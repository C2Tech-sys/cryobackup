package maintain

// selfStoppedRun reports that a self-backup run failed because the worker is stopping (PL-L item
// 6): the worker is shutting down, and the failure is one restic's stderr explains, not a fact of
// its own. Exit 0 and 3 (success, partial), 10, 11 and 12 (repository missing, locked, wrong
// password) and a timeout keep their class; so does a run already classed interrupted. Such a run
// is SelfClassInterrupted, never the network class of a dying restic's stderr, as for a download
// (PL-I) and an ls (PL-L item 4).
func (w *Worker) selfStoppedRun(r execResult, class string) bool {
	if class == "" || class == SelfClassInterrupted || r.TimedOut || !w.shuttingDown() {
		return false
	}
	switch r.Exit {
	case 0, 3, 10, 11, 12:
		return false
	}
	return true
}
