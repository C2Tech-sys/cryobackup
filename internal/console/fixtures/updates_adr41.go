package fixtures

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/releases"
	"github.com/c2tech-sys/cryobackup/internal/console/store"
	"github.com/c2tech-sys/cryobackup/internal/release"
)

// ADR 0041: the agent-update world of fixtures mode, so the Releases page, the device page's
// "Agent updates" block and the digest's update warnings can be shown with no real machine and
// no releases directory. Every name is fictional and nothing is signed: the signatures are
// placeholders, and fixtures mode serves no release to any agent.
//
// It is built so that no device's primary state changes: the stable release is the version every
// fixture agent runs (1.4.2), and the devices moved to the pilot ring are ones whose primary state
// outranks OUTDATED (FAILED, STALE, PARTIAL, STUCK, BLANK, ESCROW_UNVERIFIED), so the fleet board
// reads as it did before.

// The fixture releases: one stable, one pilot (registered by LoadFixtures), one withdrawn.
const (
	ReleaseStable    = "1.4.2"
	ReleasePilot     = "1.5.0"
	ReleaseWithdrawn = "1.3.9"
	// ReleaseRejectedFile is the releases directory's one rejected file (ReleaseScan).
	ReleaseRejectedFile = "CryoBackup-1.5.1.manifest.json"
)

// UpdateFixture is one device's scripted update state.
type UpdateFixture struct {
	Host, Ring, Pin string
	Version, State  string // "" State: the device never reported one
	Reason          string
	Attempt         int
	SinceAgo        time.Duration
	Blocked         bool // the version rolled back here and is blocked until a retry
	InstallExitCode *int
}

// UpdateFixtures lists the scripted devices; every other device never reported an update state.
func UpdateFixtures() []UpdateFixture {
	return []UpdateFixture{
		{Host: "FRONTDESK-01", Ring: "pilot", Version: ReleasePilot, State: "failed", Reason: "hash_mismatch", Attempt: 2, SinceAgo: 3 * time.Hour},
		{Host: "LT-OPTOM-04", Ring: "pilot", Version: ReleasePilot, State: "waiting", Reason: "window", Attempt: 1, SinceAgo: 5 * time.Hour},
		{Host: "RECEPTION-2", Ring: "pilot", Version: ReleasePilot, State: "downloading", Attempt: 1, SinceAgo: 4 * time.Minute},
		{Host: "EXAM-ROOM-3", Ring: "pilot", Version: ReleasePilot, State: "pending", Attempt: 1, SinceAgo: 40 * time.Minute},
		{Host: "SCAN-STATION-1", Ring: "pilot", Version: ReleasePilot, State: "verifying", Attempt: 1, SinceAgo: time.Minute},
		{Host: "TECH-BENCH-07", Ring: "pilot", Version: ReleasePilot, State: "rolled_back", Reason: "not_confirmed", Attempt: 1, SinceAgo: 26 * time.Hour, Blocked: true},
		{Host: "DR-LAPTOP-03", Pin: ReleasePilot, Version: ReleasePilot, State: "installing", Attempt: 1, SinceAgo: 2 * time.Minute},
		{Host: "DR-OFFICE-PC", Version: ReleaseStable, State: "updated", Attempt: 1, SinceAgo: 20 * 24 * time.Hour},
		{Host: "LEGAL-PC-01", Version: ReleaseStable, State: "updated", Attempt: 1, SinceAgo: 21 * 24 * time.Hour},
		{Host: "OPS-ND-01", Version: ReleaseStable, State: "updated", Attempt: 1, SinceAgo: 22 * 24 * time.Hour},
		// Pinned to the release that was withdrawn later: held, offered nothing.
		{Host: "KIOSK-WAIT-01", Pin: ReleaseWithdrawn},
	}
}

const day = 24 * time.Hour

func upID(n int) string {
	const alpha = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	b := []byte("01JADR41UPD000000000000000")
	for i := len(b) - 1; n > 0 && i > len(b)-5; i-- {
		b[i] = alpha[n%32]
		n /= 32
	}
	return string(b)
}

// SeedUpdates adds the update world to a database LoadFixtures filled: the stable and the
// withdrawn release beside LoadFixtures' pilot one, the pilot ring, the pins, every update state
// and one block. It writes the rows directly (like LoadFixtures), so it adds no audit row. Call it
// once; a second call fails on the ids.
func SeedUpdates(ctx context.Context, st *store.Store, now time.Time) error {
	now = now.UTC()
	ms := func(d time.Duration) int64 { return now.Add(-d).UnixMilli() }
	return st.Write(ctx, func(tx *store.Tx) error {
		type rel struct {
			version, channel, notes       string
			released, promoted, withdrawn time.Duration
		}
		for i, r := range []rel{
			{ReleaseWithdrawn, "stable", "Fixture release: withdrawn after a reported problem", 60 * day, 53 * day, 20 * day},
			{ReleaseStable, "stable", "Fixture release: the version the fleet runs", 30 * day, 23 * day, 0},
		} {
			at := now.Add(-r.released).Truncate(time.Second)
			name := "CryoBackup-" + r.version + ".msi"
			sum := strings.Repeat(string("23"[i]), 64)
			m, err := release.Manifest{Format: release.ManifestFormat, Product: release.Product, Version: r.version, ReleasedAt: at,
				MinWindowsBuild: 17763, ResticVersion: "0.19.1", ResticSHA256: strings.Repeat("0", 64), Notes: r.notes,
				Artifacts: []release.Artifact{{Name: name, Kind: release.ArtifactKindMSI, Size: 14 << 20, SHA256: sum}}}.Marshal()
			if err != nil {
				return err
			}
			var withdrawn any
			if r.withdrawn > 0 {
				withdrawn = ms(r.withdrawn)
			}
			if _, err := tx.Exec(`INSERT INTO agent_releases (id, version, channel, sha256, signature, restic_version, restic_sha256, min_os,
					manifest, artifact_ref, released_at, promoted_at, withdrawn_at, notes, created_at, updated_at)
				VALUES (?,?,?,?, 'ed25519:0000000000000000:fixture', '0.19.1', ?, '17763', ?,?,?,?,?,?,?,?)`,
				upID(i+1), r.version, r.channel, sum, strings.Repeat("0", 64), string(m), name, at.UnixMilli(), ms(r.promoted), withdrawn,
				r.notes, at.UnixMilli(), now.UnixMilli()); err != nil {
				return err
			}
		}
		for _, f := range UpdateFixtures() {
			var id string
			err := tx.QueryRow(`SELECT id FROM devices WHERE hostname = ?`, f.Host).Scan(&id)
			if errors.Is(err, sql.ErrNoRows) {
				return errors.New("fixtures: the update world needs LoadFixtures first")
			}
			if err != nil {
				return err
			}
			if f.Ring != "" {
				if _, err := tx.Exec(`UPDATE devices SET update_ring = ? WHERE id = ?`, f.Ring, id); err != nil {
					return err
				}
			}
			if f.Pin != "" {
				if _, err := tx.Exec(`UPDATE devices SET target_version = ? WHERE id = ?`, f.Pin, id); err != nil {
					return err
				}
			}
			if f.State == "" {
				continue
			}
			var reason any
			if f.Reason != "" {
				reason = f.Reason
			}
			since := ms(f.SinceAgo)
			reported := ms(time.Minute)
			if _, err := tx.Exec(`INSERT INTO device_update_state (device_id, target_version, state, reason, attempt, install_exit_code, since,
					reported_at, rollback_evaluated, created_at, updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
				id, f.Version, f.State, reason, f.Attempt, f.InstallExitCode, since, reported, boolInt(f.Blocked), since, reported); err != nil {
				return err
			}
			if f.Blocked {
				if _, err := tx.Exec(`INSERT INTO device_update_blocks (device_id, version, reason, blocked_at, created_at, updated_at) VALUES (?,?,?,?,?,?)`,
					id, f.Version, f.Reason, since, since, since); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// ReleaseScan is fixtures mode's releases directory (health.Releases.Scan): one file that was
// rejected because its signature does not verify. The registered releases' own files are not
// listed: fixtures mode has no directory, and an accepted file shows nowhere on the page.
func ReleaseScan() ([]releases.Result, error) {
	return []releases.Result{{File: ReleaseRejectedFile, Reason: releases.ReasonSignatureInvalid,
		Detail:      "The signature does not verify over this manifest; the file was changed after signing, or the signature belongs to another manifest.",
		Fingerprint: strings.Repeat("f", 64)}}, nil
}

// ReleaseCheckJob is fixtures mode's release-check job_state row: its newest pass finished six
// minutes before now and succeeded (fixtures mode runs no job).
func ReleaseCheckJob(now time.Time) *store.JobState {
	started, finished := now.Add(-6*time.Minute).UTC(), now.Add(-6*time.Minute+800*time.Millisecond).UTC()
	return &store.JobState{Name: "release-check", LastStartedAt: &started, LastFinishedAt: &finished, LastStatus: "ok", RunCount: 1}
}
