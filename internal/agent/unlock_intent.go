package agent

import (
	"context"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/c2tech-sys/cryobackup/internal/agent/journal"
	"github.com/c2tech-sys/cryobackup/internal/agent/supervisor"
	"github.com/c2tech-sys/cryobackup/internal/restic"
)

// The unlock intent (PL-F) is the set of runs whose restic may have left its
// repository lock behind: a backup or restore the start closed because the
// previous process died with it (noteClosedAtStart), and any run whose restic
// the supervisor had to kill (runRestic, supervisor.Result.Killed). It lives in
// the journal (journal.KVUnlockIntent), so a service that stops, or a New that
// fails after the stale runs were closed, does not lose it: the next start
// reads it and runs "restic unlock" (startUnlock). An id leaves the set only
// when an unlock started after it was added has succeeded; a failed unlock
// keeps it. "restic unlock" (never --remove-all) removes stale locks only: a
// lock whose process is gone on this host, or one older than restic's
// staleness bound.

// unlockResult is what one "restic unlock" reported.
type unlockResult struct {
	exit  int
	class restic.ErrorClass // restic's dominant stderr class
	// removed is the number of locks restic said it removed, or -1 when it
	// said nothing (restic 0.19.1 prints "successfully removed <n> locks"
	// only when it removed at least one).
	removed int
}

// unlockRemovedRE is restic's own report of a successful unlock that removed
// locks (cmd_unlock.go, restic 0.19.1).
var unlockRemovedRE = regexp.MustCompile(`(?m)^successfully removed ([0-9]+) locks?\r?$`)

// unlockRemoved reads the number of removed locks from restic unlock's
// stdout; -1 when restic did not report one.
func unlockRemoved(stdout []byte) int {
	m := unlockRemovedRE.FindSubmatch(stdout)
	if m == nil {
		return -1
	}
	n, err := strconv.Atoi(string(m[1]))
	if err != nil {
		return -1
	}
	return n
}

// unlockSucceeded logs a successful unlock in words that claim no more than
// restic reported: a count when restic gave one, otherwise only that the
// unlock ran and succeeded. The two messages of each caller are constants.
func (a *Agent) unlockSucceeded(removedMsg, ranMsg string, r unlockResult, attrs ...any) {
	if r.removed > 0 {
		a.log.Info(removedMsg, append(attrs, "removed", r.removed)...)
		return
	}
	a.log.Info(ranMsg, attrs...)
}

// runRestic runs one restic child that belongs to run id. A child the
// supervisor ended by force could not remove its repository lock, so the run
// is added to the unlock intent for the next start's unlock.
func (a *Agent) runRestic(ctx context.Context, id string, spec supervisor.Spec) (supervisor.Result, error) {
	res, err := a.sup.Run(ctx, spec)
	if err == nil && res.Killed && id != "" {
		a.log.Warn("restic was ended by force and may have left its repository lock; the next agent start runs restic unlock",
			"run", id, "kind", string(spec.Command.Kind), "cancel_mode", res.CancelMode)
		a.addUnlockIntent(context.WithoutCancel(ctx), id)
	}
	return res, err
}

// unlockIntent returns the ids in the unlock intent.
func (a *Agent) unlockIntent(ctx context.Context) ([]string, error) {
	a.kvSetMu.Lock()
	defer a.kvSetMu.Unlock()
	return a.kvSet(ctx, journal.KVUnlockIntent)
}

// addUnlockIntent adds id to the unlock intent. A journal that cannot store it
// is said loudly: the lock is then left to restic's staleness rule.
func (a *Agent) addUnlockIntent(ctx context.Context, id string) {
	if err := a.kvSetAdd(ctx, journal.KVUnlockIntent, id); err != nil {
		a.log.Error("the unlock intent could not be saved in the journal; a stale lock may remain until restic treats it as stale",
			"run", id, "err", err.Error())
	}
}

// clearUnlockIntent removes ids, the runs an unlock that has just succeeded
// was started for, from the unlock intent. Ids added meanwhile stay.
func (a *Agent) clearUnlockIntent(ctx context.Context, ids []string) {
	if err := a.kvSetRemove(ctx, journal.KVUnlockIntent, ids...); err != nil {
		a.log.Error("the unlock intent could not be cleared in the journal; the next start unlocks again", "err", err.Error())
	}
}

// kvSet reads the comma-separated id set stored under key. The caller holds
// kvSetMu.
func (a *Agent) kvSet(ctx context.Context, key string) ([]string, error) {
	v, ok, err := a.jr.KVGet(ctx, key)
	if err != nil || !ok {
		return nil, err
	}
	var out []string
	for _, id := range strings.Split(v, ",") {
		if id = strings.TrimSpace(id); id != "" {
			out = append(out, id)
		}
	}
	return out, nil
}

// kvSetWrite stores ids (sorted, each once) under key, or deletes the key when
// there are none. The caller holds kvSetMu.
func (a *Agent) kvSetWrite(ctx context.Context, key string, ids []string) error {
	if len(ids) == 0 {
		return a.jr.KVDelete(ctx, key)
	}
	sort.Strings(ids)
	return a.jr.KVSet(ctx, key, strings.Join(ids, ","))
}

// kvSetAdd adds id to the set under key.
func (a *Agent) kvSetAdd(ctx context.Context, key, id string) error {
	a.kvSetMu.Lock()
	defer a.kvSetMu.Unlock()
	ids, err := a.kvSet(ctx, key)
	if err != nil {
		return err
	}
	for _, have := range ids {
		if have == id {
			return nil
		}
	}
	return a.kvSetWrite(ctx, key, append(ids, id))
}

// kvSetRemove removes ids from the set under key.
func (a *Agent) kvSetRemove(ctx context.Context, key string, ids ...string) error {
	_, err := a.kvSetTake(ctx, key, ids...)
	return err
}

// kvSetTake removes ids from the set under key and reports whether any of them
// was in it.
func (a *Agent) kvSetTake(ctx context.Context, key string, ids ...string) (bool, error) {
	a.kvSetMu.Lock()
	defer a.kvSetMu.Unlock()
	have, err := a.kvSet(ctx, key)
	if err != nil {
		return false, err
	}
	drop := make(map[string]bool, len(ids))
	for _, id := range ids {
		drop[id] = true
	}
	keep := have[:0:0]
	found := false
	for _, id := range have {
		if drop[id] {
			found = true
			continue
		}
		keep = append(keep, id)
	}
	if !found {
		return false, nil
	}
	return true, a.kvSetWrite(ctx, key, keep)
}
