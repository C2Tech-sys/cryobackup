package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/release"
)

// This file is the release registry of ADR 0041: the agent releases the release-check job
// registered from the releases directory (agent_releases), and the one rule that decides which
// release a device should run (releaseTarget). The OUTDATED state (facts.go), the agent's
// GET /release and the Releases screens all use that rule, so they never disagree.

// Release channels (agent_releases.channel), which are also the update rings
// (devices.update_ring).
const (
	ReleaseChannelPilot  = "pilot"
	ReleaseChannelStable = "stable"
)

// AgentRelease is a registered release.
type AgentRelease struct {
	ID      string
	Version string // release X.Y.Z
	Channel string // pilot | stable
	// SHA256 and ArtifactRef are the MSI's SHA-256 and its file name in the releases directory.
	SHA256      string
	ArtifactRef string
	// Signature is the signature string over Manifest; Manifest is the signed bytes, exactly as
	// they were read from the releases directory. Neither is ever re-encoded.
	Signature string
	Manifest  []byte
	// ResticVersion and ResticSHA256 describe the restic.exe inside the MSI; MinOS is the
	// manifest's min_windows_build.
	ResticVersion string
	ResticSHA256  string
	MinOS         string
	ReleasedAt    time.Time // the manifest's released_at
	PromotedAt    *time.Time
	WithdrawnAt   *time.Time
	Notes         string // the manifest's notes
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// Withdrawn reports whether the release was withdrawn: it is offered to no device.
func (r AgentRelease) Withdrawn() bool { return r.WithdrawnAt != nil }

const releaseCols = `id, version, channel, sha256, signature, restic_version, restic_sha256, min_os, manifest,
	artifact_ref, released_at, promoted_at, withdrawn_at, notes, created_at, updated_at`

func scanRelease(sc scanner) (AgentRelease, error) {
	var r AgentRelease
	var manifest string
	var released, c, u int64
	var promoted, withdrawn sql.NullInt64
	var notes sql.NullString
	err := sc.Scan(&r.ID, &r.Version, &r.Channel, &r.SHA256, &r.Signature, &r.ResticVersion, &r.ResticSHA256, &r.MinOS,
		&manifest, &r.ArtifactRef, &released, &promoted, &withdrawn, &notes, &c, &u)
	if err != nil {
		return AgentRelease{}, err
	}
	r.Manifest = []byte(manifest)
	r.ReleasedAt, r.PromotedAt, r.WithdrawnAt = timeOf(released), ptrTime(promoted), ptrTime(withdrawn)
	r.Notes, r.CreatedAt, r.UpdatedAt = notes.String, timeOf(c), timeOf(u)
	return r, nil
}

// ReleaseRegistration is a release the release-check job found in the releases directory and
// whose signature it verified (internal/console/releases).
type ReleaseRegistration struct {
	// Manifest is the manifest file's bytes, exactly; Signature its signature string.
	Manifest  []byte
	Signature string
	// ArtifactRef is the MSI's file name, the manifest's artifacts[0].name.
	ArtifactRef string
}

// RegisterOutcome is what RegisterRelease did.
type RegisterOutcome int

// RegisterRelease outcomes.
const (
	// ReleaseRegistered: a new row on channel pilot, audited.
	ReleaseRegistered RegisterOutcome = iota + 1
	// ReleaseKnown: the version is registered with these exact bytes. Nothing written.
	ReleaseKnown
	// ReleaseDiffers: the version is registered with different manifest or signature bytes (a
	// re-signed file). Nothing written: a registered release is never changed.
	ReleaseDiffers
)

// RegisterRelease registers a verified release on channel pilot (ADR 0041 decision 3), with
// one "release.register" audit row by the system. It is idempotent: a version already
// registered, on any channel and withdrawn or not, is never changed or added again
// (ReleaseKnown or ReleaseDiffers). The bytes are parsed again here, so a row can only hold a
// valid manifest whose MSI is ArtifactRef; the signature itself is the caller's to verify (the
// store holds no keys). Invalid input is ErrInvalid.
func (s *Store) RegisterRelease(ctx context.Context, in ReleaseRegistration) (RegisterOutcome, error) {
	m, err := release.ParseManifest(in.Manifest)
	if err != nil {
		return 0, invalidf("release manifest: %v", err)
	}
	art, ok := m.MSI()
	if !ok || art.Name != in.ArtifactRef || in.Signature == "" {
		return 0, invalidf("release registration: the artifact or signature does not match the manifest")
	}
	var out RegisterOutcome
	err = s.Write(ctx, func(tx *Tx) error {
		cur, err := one(tx, `SELECT `+releaseCols+` FROM agent_releases WHERE version = ? ORDER BY created_at LIMIT 1`, []any{m.Version}, scanRelease)
		switch {
		case err == nil:
			out = ReleaseKnown
			if string(cur.Manifest) != string(in.Manifest) || cur.Signature != in.Signature {
				out = ReleaseDiffers
			}
			return nil
		case !errors.Is(err, ErrNotFound):
			return err
		}
		now := tx.nowMS()
		id := tx.id()
		if _, err := tx.Exec(`INSERT INTO agent_releases (id, version, channel, sha256, signature, restic_version, restic_sha256, min_os,
			manifest, artifact_ref, released_at, notes, created_at, updated_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			id, m.Version, ReleaseChannelPilot, art.SHA256, in.Signature, m.ResticVersion, m.ResticSHA256, strconv.Itoa(m.MinWindowsBuild),
			string(in.Manifest), art.Name, m.ReleasedAt.UnixMilli(), nullStr(m.Notes), now, now); err != nil {
			return err
		}
		out = ReleaseRegistered
		return audited(tx, AuditEvent{ActorType: "system", Method: "system", ActorLabel: "release-check", Action: "release.register",
			ObjectType: "release", ObjectID: id, Result: "ok",
			Details: jsonObject(map[string]any{"version": m.Version, "channel": ReleaseChannelPilot, "artifact": art.Name, "size": art.Size})})
	})
	if err != nil {
		return 0, err
	}
	return out, nil
}

// GetRelease returns the registered release of a version, withdrawn or not (ErrNotFound).
func (s *Store) GetRelease(ctx context.Context, version string) (AgentRelease, error) {
	var out AgentRelease
	err := s.Read(ctx, func(tx *Tx) error {
		var err error
		out, err = getRelease(tx, version)
		return err
	})
	return out, err
}

func getRelease(tx *Tx, version string) (AgentRelease, error) {
	return one(tx, `SELECT `+releaseCols+` FROM agent_releases WHERE version = ? ORDER BY created_at LIMIT 1`, []any{version}, scanRelease)
}

// AgentReleaseTarget returns the release the authenticated device should run (releaseTarget),
// and false when there is none: updates off (nothing registered), every candidate withdrawn or
// blocked for the device, or a retired device.
func (s *Store) AgentReleaseTarget(ctx context.Context, deviceID string) (AgentRelease, bool, error) {
	var out AgentRelease
	var found bool
	err := s.Read(ctx, func(tx *Tx) error {
		dev, err := getDevice(tx, ScopeAll(), deviceID)
		if err != nil {
			return err
		}
		if dev.RetiredAt != nil {
			return nil
		}
		rels, err := offerableReleases(tx)
		if err != nil {
			return err
		}
		blocked, err := blockedVersions(tx, deviceID)
		if err != nil {
			return err
		}
		out, found = releaseTarget(rels, dev.UpdateRing, dev.TargetVersion, blocked)
		return nil
	})
	return out, found, err
}

// offerableReleases reads every release that is not withdrawn. The fleet has a handful.
func offerableReleases(tx *Tx) ([]AgentRelease, error) {
	return collect(tx, `SELECT `+releaseCols+` FROM agent_releases WHERE withdrawn_at IS NULL ORDER BY created_at, id`, nil, scanRelease)
}

// blockedVersions reads the versions blocked for a device after a rollback (ADR 0041 decision 5).
func blockedVersions(tx *Tx, deviceID string) (map[string]bool, error) {
	vs, err := collect(tx, `SELECT version FROM device_update_blocks WHERE device_id = ?`, []any{deviceID}, func(sc scanner) (string, error) {
		var v string
		return v, sc.Scan(&v)
	})
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(vs))
	for _, v := range vs {
		out[v] = true
	}
	return out, nil
}

// ringSees reports whether devices on a ring are offered releases of a channel: the pilot ring
// takes pilot and stable releases, the stable ring stable releases only (ADR 0041 decision 3).
func ringSees(ring, channel string) bool {
	return channel == ReleaseChannelStable || (ring == ReleaseChannelPilot && channel == ReleaseChannelPilot)
}

// releaseTarget is the one target rule (ADR 0041 decision 3, architecture §4.1 expected_version).
// rels are the releases that are not withdrawn.
//
// A pin always wins. A pinned device's target is its pin when the pinned version is among rels
// and not blocked for the device, and otherwise there is none: a pin means "hold here", so a pin
// that is unregistered, withdrawn or blocked offers the device nothing and never falls back to
// the ring, which could move it to a version the operator did not choose (pinHold says which).
// A pin is a choice of version, not of channel: a stable device may be pinned to a pilot release.
//
// An unpinned device's target is the newest of rels its ring sees that is not blocked. Newest is
// by release.Compare on the version (0.5.10 is newer than 0.5.9), never by released_at or text
// order.
func releaseTarget(rels []AgentRelease, ring, pin string, blocked map[string]bool) (AgentRelease, bool) {
	if pin != "" {
		if blocked[pin] {
			return AgentRelease{}, false
		}
		for _, r := range rels {
			if r.Version == pin && r.WithdrawnAt == nil {
				return r, true
			}
		}
		return AgentRelease{}, false
	}
	var best AgentRelease
	var bestV release.Version
	found := false
	for _, r := range rels {
		v, err := release.ParseVersion(r.Version)
		if err != nil || r.WithdrawnAt != nil || blocked[r.Version] || !ringSees(ring, r.Channel) {
			continue
		}
		if !found || release.Compare(v, bestV) > 0 {
			best, bestV, found = r, v, true
		}
	}
	return best, found
}

// jsonObject marshals an audit details object; the maps here hold only strings, numbers and
// booleans, which always marshal.
func jsonObject(m map[string]any) []byte {
	b, _ := json.Marshal(m)
	return b
}

// Why a pinned device is offered nothing (DeviceUpdateInfo.Held).
const (
	HeldPinUnregistered = "pin_unregistered" // the pinned version is not a registered release
	HeldPinWithdrawn    = "pin_withdrawn"    // the pinned release was withdrawn
	HeldPinBlocked      = "pin_blocked"      // the pinned release rolled back on this device and waits for a retry
)

// pinHold says why a pin holds the device with no target: "" when the device is not pinned or
// its pin is offerable.
func pinHold(tx *Tx, pin string, blocked map[string]bool) (string, error) {
	if pin == "" {
		return "", nil
	}
	r, err := getRelease(tx, pin)
	switch {
	case errors.Is(err, ErrNotFound):
		return HeldPinUnregistered, nil
	case err != nil:
		return "", err
	case r.WithdrawnAt != nil:
		return HeldPinWithdrawn, nil
	case blocked[pin]:
		return HeldPinBlocked, nil
	}
	return "", nil
}
