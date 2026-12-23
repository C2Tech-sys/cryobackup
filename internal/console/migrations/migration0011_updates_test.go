package migrations

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// ADR 0041: 0011 adds device_update_state, device_update_blocks and agent_releases.promoted_at.
// Applied to a populated schema-10 database it keeps every existing row as it was (a release row
// included), leaves promoted_at NULL, and the new tables enforce their rules and cascade with the
// device.
func TestMigration0011OnAPopulatedDatabase(t *testing.T) {
	ctx := context.Background()
	_, conn := openConn(t, filepath.Join(t.TempDir(), "m.db"))
	if _, err := applyUpTo(ctx, conn, fixedNow, 10); err != nil {
		t.Fatal(err)
	}
	const (
		cust = "01JCUST000000000000000000A"
		dev  = "01JDEV0000000000000000ACTV"
		rel  = "01JREL0000000000000000000A"
	)
	hex := strings.Repeat("a", 64)
	for _, q := range []string{
		`INSERT INTO storage_targets (id, name, provider, endpoint, bucket, gateway_url, credential_ref, created_at, updated_at) VALUES ('01JTARGET0000000000000000A', 'Example', 'wasabi', 's3.example.invalid', 'b', 'https://gateway.example.invalid', 'REF', 1700000000000, 1700000000000)`,
		`INSERT INTO customers (id, name, slug, storage_target_id, created_at, updated_at) VALUES ('` + cust + `', 'Example', 'example', '01JTARGET0000000000000000A', 1700000000000, 1700000000000)`,
		`INSERT INTO devices (id, customer_id, hostname, agent_version, update_ring, target_version, enrolled_at, enrolled_via, repo_path, created_at, updated_at) VALUES ('` + dev + `', '` + cust + `', 'HOST-A', '0.4.2', 'pilot', '0.5.0', 1700000000000, 'token', 'fleet/` + dev + `/', 1700000000000, 1700000000000)`,
		`INSERT INTO agent_releases (id, version, channel, sha256, signature, restic_version, restic_sha256, min_os, manifest, artifact_ref, released_at, created_at, updated_at)
			VALUES ('` + rel + `', '0.5.0', 'stable', '` + hex + `', 'sig', '0.18.1', '` + hex + `', '17763', '{"format":1}', 'CryoBackup-0.5.0.msi', 1700000000000, 1700000000000, 1700000000000)`,
	} {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			t.Fatalf("seed at version 10: %v", err)
		}
	}
	snapshot := func() []string {
		return rowsOf(t, conn, `SELECT id || '|' || version || '|' || channel || '|' || manifest || '|' || artifact_ref || '|' || COALESCE(withdrawn_at, 'NULL') FROM agent_releases
			UNION ALL SELECT id || '|' || hostname || '|' || update_ring || '|' || target_version || '|' || agent_version FROM devices`)
	}
	before := snapshot()
	if applied, err := applyUpTo(ctx, conn, fixedNow, 11); err != nil || len(applied) != 1 || applied[0] != 11 {
		t.Fatalf("applied %v, %v", applied, err)
	}
	if after := snapshot(); strings.Join(before, "\n") != strings.Join(after, "\n") {
		t.Fatalf("rows changed by 0011:\nbefore %q\nafter  %q", before, after)
	}
	if n := count(t, conn, `SELECT count(*) FROM agent_releases WHERE promoted_at IS NULL`); n != 1 {
		t.Fatalf("promoted_at of the existing release: %d NULL rows, want 1", n)
	}

	exec := func(q string, args ...any) error {
		_, err := conn.ExecContext(ctx, q, args...)
		return err
	}
	const state = `INSERT INTO device_update_state (device_id, target_version, state, reason, attempt, install_exit_code, since, reported_at, created_at, updated_at)
		VALUES (?, '0.5.0', ?, ?, ?, ?, 1750000000000, 1750000000000, 1750000000000, 1750000000000)`
	for _, c := range []struct {
		name   string
		state  string
		reason any
		try    int
		code   any
		ok     bool
	}{
		{"pending without a reason", "pending", nil, 1, nil, true},
		{"pending with a reason", "pending", "busy", 1, nil, false},
		{"waiting without a reason", "waiting", nil, 1, nil, false},
		{"an unknown state", "sleeping", nil, 1, nil, false},
		{"an unknown reason", "failed", "bad_luck", 1, nil, false},
		{"attempt 0", "pending", nil, 0, nil, false},
		{"an exit code without install_failed", "failed", "disk_full", 1, 1603, false},
		{"install_failed with its exit code", "failed", "install_failed", 2, 1603, true},
	} {
		_ = exec(`DELETE FROM device_update_state`)
		err := exec(state, dev, c.state, c.reason, c.try, c.code)
		if (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want accepted %v", c.name, err, c.ok)
		}
	}
	const block = `INSERT INTO device_update_blocks (device_id, version, reason, blocked_at, created_at, updated_at) VALUES (?, ?, ?, 1750000000000, 1, 1)`
	if err := exec(block, dev, "0.5.0", "not_confirmed"); err != nil {
		t.Fatalf("a block: %v", err)
	}
	if err := exec(block, dev, "0.5.0", "install_failed"); err == nil {
		t.Error("a second block of the same (device, version) was accepted")
	}
	if err := exec(block, dev, "0.5.1", "busy"); err == nil {
		t.Error("a block with a waiting reason was accepted")
	}
	if err := exec(`UPDATE agent_releases SET promoted_at = 1750000000000 WHERE id = ?`, rel); err != nil {
		t.Errorf("promoted_at on a stable release: %v", err)
	}
	if err := exec(`UPDATE agent_releases SET channel = 'pilot' WHERE id = ?`, rel); err == nil {
		t.Error("a promoted release moved back to pilot")
	}
	// Both tables go with the device (ADR 0019 purge).
	if err := exec(`DELETE FROM devices WHERE id = ?`, dev); err != nil {
		t.Fatal(err)
	}
	if n := count(t, conn, `SELECT (SELECT count(*) FROM device_update_state) + (SELECT count(*) FROM device_update_blocks)`); n != 0 {
		t.Errorf("%d update rows left after the device was deleted", n)
	}
}
