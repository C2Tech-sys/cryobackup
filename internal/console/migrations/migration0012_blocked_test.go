package migrations

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// ADR 0042: 0012 adds device_presence.backups_blocked, backups_blocked_since and
// backups_blocked_cleared_at. Applied to a populated schema-11 database it keeps every existing row,
// and the new columns are NULL.
func TestMigration0012OnAPopulatedDatabase(t *testing.T) {
	ctx := context.Background()
	_, conn := openConn(t, filepath.Join(t.TempDir(), "m.db"))
	if _, err := applyUpTo(ctx, conn, fixedNow, 11); err != nil {
		t.Fatal(err)
	}
	const (
		cust = "01JCUST000000000000000000A"
		dev  = "01JDEV0000000000000000ACTV"
	)
	for _, q := range []string{
		`INSERT INTO storage_targets (id, name, provider, endpoint, bucket, gateway_url, credential_ref, created_at, updated_at) VALUES ('01JTARGET0000000000000000A', 'Example', 'wasabi', 's3.example.invalid', 'b', 'https://gateway.example.invalid', 'REF', 1700000000000, 1700000000000)`,
		`INSERT INTO customers (id, name, slug, storage_target_id, created_at, updated_at) VALUES ('` + cust + `', 'Example', 'example', '01JTARGET0000000000000000A', 1700000000000, 1700000000000)`,
		`INSERT INTO devices (id, customer_id, hostname, enrolled_at, enrolled_via, repo_path, created_at, updated_at) VALUES ('` + dev + `', '` + cust + `', 'HOST-A', 1700000000000, 'token', 'fleet/` + dev + `/', 1700000000000, 1700000000000)`,
		`INSERT INTO device_presence (device_id, received_at, agent_version, service_state, last_error_class, source_ip, created_at, updated_at)
			VALUES ('` + dev + `', 1750000000000, '0.4.2', 'idle', 'internal', '192.0.2.7', 1750000000000, 1750000000000)`,
	} {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			t.Fatalf("seed at version 11: %v", err)
		}
	}
	snapshot := func() []string {
		return rowsOf(t, conn, `SELECT device_id || '|' || received_at || '|' || agent_version || '|' || service_state || '|' || last_error_class || '|' || source_ip || '|' || updated_at FROM device_presence`)
	}
	before := snapshot()
	if applied, err := applyUpTo(ctx, conn, fixedNow, 12); err != nil || len(applied) != 1 || applied[0] != 12 {
		t.Fatalf("applied %v, %v", applied, err)
	}
	if after := snapshot(); len(after) != 1 || strings.Join(before, "\n") != strings.Join(after, "\n") {
		t.Fatalf("rows changed by 0012:\nbefore %q\nafter  %q", before, after)
	}
	if n := count(t, conn, `SELECT count(*) FROM device_presence WHERE backups_blocked IS NULL AND backups_blocked_since IS NULL AND backups_blocked_cleared_at IS NULL`); n != 1 {
		t.Fatalf("new columns of the existing row: %d NULL rows, want 1", n)
	}
	// No CHECK on the value: a stored one this console does not know (left by a newer console) stays.
	if _, err := conn.ExecContext(ctx, `UPDATE device_presence SET backups_blocked = 'something_new', backups_blocked_since = 1750000000000`); err != nil {
		t.Errorf("an unknown value was refused: %v", err)
	}
	if _, err := conn.ExecContext(ctx, `UPDATE device_presence SET backups_blocked_since = 1750000000`); err == nil {
		t.Error("a seconds-epoch time was accepted")
	}
	if _, err := conn.ExecContext(ctx, `UPDATE device_presence SET backups_blocked_cleared_at = 1750000000`); err == nil {
		t.Error("a seconds-epoch clear time was accepted")
	}
}
