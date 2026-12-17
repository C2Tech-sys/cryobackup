package migrations

import (
	"context"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// ADR 0037: 0009 rebuilds alarm_episodes to accept the subject 'console'. A populated schema-8
// database must come through with every row and column, every NULL, every index and the old
// uniqueness rules, and nothing may reference the table (the rebuild's safety argument).
func TestMigration0009RebuildKeepsRowsIndexesAndRules(t *testing.T) {
	ctx := context.Background()
	_, conn := openConn(t, filepath.Join(t.TempDir(), "m.db"))
	if _, err := applyUpTo(ctx, conn, fixedNow, 8); err != nil {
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
		// Every column filled on the first row, the NULL ones on the others.
		`INSERT INTO alarm_episodes (id, subject_type, device_id, customer_id, alarm_type, opened_at, state_since, notified_at, closed_at, recovery_notified_at, created_at, updated_at)
			VALUES ('01JEP00000000000000000000A', 'device', '` + dev + `', NULL, 'FAILED', 1750000000000, 1749999000000, 1750000050000, 1750000100000, 1750000200000, 1750000001000, 1750000201000)`,
		`INSERT INTO alarm_episodes (id, subject_type, device_id, customer_id, alarm_type, opened_at, state_since, created_at, updated_at)
			VALUES ('01JEP00000000000000000000B', 'device', '` + dev + `', NULL, 'FAILED', 1750001000000, 1750000900000, 1750001000000, 1750001000000)`,
		`INSERT INTO alarm_episodes (id, subject_type, device_id, customer_id, alarm_type, opened_at, state_since, notified_at, created_at, updated_at)
			VALUES ('01JEP00000000000000000000C', 'customer', NULL, '` + cust + `', 'MISSING', 1750002000000, 1750001900000, 1750002050000, 1750002000000, 1750002050000)`,
	} {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			t.Fatalf("seed at version 8: %v", err)
		}
	}
	// Nothing may reference the table: DROP TABLE would cascade into it (the rebuild's safety argument).
	if n := count(t, conn, `SELECT count(*) FROM sqlite_master WHERE sql LIKE '%REFERENCES alarm_episodes%' OR sql LIKE '%REFERENCES "alarm_episodes"%' OR (type IN ('trigger', 'view') AND sql LIKE '%alarm_episodes%')`); n != 0 {
		t.Fatalf("%d objects of the version-8 schema refer to alarm_episodes: 0009 must not DROP it", n)
	}
	rowsOf := func() []string {
		r, err := conn.QueryContext(ctx, `SELECT id || '|' || subject_type || '|' || COALESCE(device_id, 'NULL') || '|' || COALESCE(customer_id, 'NULL') || '|' || alarm_type || '|' || opened_at || '|' || state_since || '|' ||
			COALESCE(notified_at, 'NULL') || '|' || COALESCE(closed_at, 'NULL') || '|' || COALESCE(recovery_notified_at, 'NULL') || '|' || created_at || '|' || updated_at FROM alarm_episodes ORDER BY rowid`)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		var out []string
		for r.Next() {
			var s string
			if err := r.Scan(&s); err != nil {
				t.Fatal(err)
			}
			out = append(out, s)
		}
		return out
	}
	before := rowsOf()
	if len(before) != 3 {
		t.Fatalf("seeded %d rows", len(before))
	}
	indexSQL := func() map[string]string {
		r, err := conn.QueryContext(ctx, `SELECT name, COALESCE(sql, '') FROM sqlite_master WHERE type = 'index' AND tbl_name = 'alarm_episodes'`)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		out := map[string]string{}
		for r.Next() {
			var n, s string
			if err := r.Scan(&n, &s); err != nil {
				t.Fatal(err)
			}
			out[n] = s
		}
		return out
	}
	indexesBefore := indexSQL()

	if applied, err := applyUpTo(ctx, conn, fixedNow, 9); err != nil || len(applied) != 1 || applied[0] != 9 {
		t.Fatalf("applied %v, %v", applied, err)
	}

	after := rowsOf()
	if strings.Join(before, "\n") != strings.Join(after, "\n") {
		t.Errorf("rows changed by the rebuild:\nbefore %q\nafter  %q", before, after)
	}
	indexesAfter := indexSQL()
	for name, def := range indexesBefore {
		if got, ok := indexesAfter[name]; !ok || got != def {
			t.Errorf("index %s after 0009 = %q, want %q", name, got, def)
		}
	}
	if _, ok := indexesAfter["uq_alarm_episodes_open_console"]; !ok || len(indexesAfter) != len(indexesBefore)+1 {
		t.Errorf("indexes after 0009 = %v, want the old ones and uq_alarm_episodes_open_console", indexesAfter)
	}
	if n := count(t, conn, `SELECT count(*) FROM sqlite_master WHERE name = 'alarm_episodes_new'`); n != 0 {
		t.Error("the temporary table is left behind")
	}

	exec := func(q string, args ...any) error {
		_, err := conn.ExecContext(ctx, q, args...)
		return err
	}
	const open = `INSERT INTO alarm_episodes (id, subject_type, device_id, customer_id, alarm_type, opened_at, state_since, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, 1750000000000, 1749999000000, 1750000000000, 1750000000000)`
	// The old uniqueness rules still hold: the seeded open FAILED episode of the device, the open customer one.
	if err := exec(open, "01JEP00000000000000000000D", "device", dev, nil, "FAILED"); err == nil {
		t.Error("a second OPEN device episode of one alarm type was accepted after the rebuild")
	}
	if err := exec(open, "01JEP00000000000000000000E", "customer", nil, cust, "MISSING"); err == nil {
		t.Error("a second OPEN customer episode of one alarm type was accepted after the rebuild")
	}
	if err := exec(open, "01JEP00000000000000000000F", "device", dev, cust, "STALE"); err == nil {
		t.Error("an episode naming a device and a customer was accepted")
	}
	if err := exec(open, "01JEP00000000000000000000G", "customer", nil, nil, "MISSING"); err == nil {
		t.Error("a customer episode without a customer was accepted")
	}
	// The console subject: no device, no customer; one open episode per alarm type.
	if err := exec(open, "01JEP00000000000000000000H", "console", nil, nil, "C01"); err != nil {
		t.Errorf("opening a console episode: %v", err)
	}
	if err := exec(open, "01JEP00000000000000000000J", "console", nil, nil, "C01"); err == nil {
		t.Error("a second OPEN console episode of one alarm type was accepted")
	}
	if err := exec(open, "01JEP00000000000000000000K", "console", nil, nil, "C05.gateway"); err != nil {
		t.Errorf("a console episode of another alarm type: %v", err)
	}
	if err := exec(open, "01JEP00000000000000000000L", "console", dev, nil, "C02"); err == nil {
		t.Error("a console episode naming a device was accepted")
	}
	if err := exec(open, "01JEP00000000000000000000M", "console", nil, cust, "C02"); err == nil {
		t.Error("a console episode naming a customer was accepted")
	}
	if err := exec(open, "01JEP00000000000000000000N", "other", nil, nil, "C02"); err == nil {
		t.Error("an unknown subject was accepted")
	}
	// The same alarm type may open again once the console episode is closed, and a device's FAILED
	// episode does not collide with a console one of the same word.
	if err := exec(`UPDATE alarm_episodes SET closed_at = 1750000100000 WHERE id = '01JEP00000000000000000000H'`); err != nil {
		t.Fatal(err)
	}
	if err := exec(open, "01JEP00000000000000000000P", "console", nil, nil, "C01"); err != nil {
		t.Errorf("a new console episode after the old one closed: %v", err)
	}
	if err := exec(open, "01JEP00000000000000000000Q", "console", nil, nil, "FAILED"); err != nil {
		t.Errorf("a console alarm type equal to a device's: %v", err)
	}
	// Cascades survive: deleting the device takes its episodes, leaves the console's and the customer's.
	if err := exec(`DELETE FROM devices WHERE id = ?`, dev); err != nil {
		t.Fatalf("deleting the device: %v", err)
	}
	if n := count(t, conn, `SELECT count(*) FROM alarm_episodes WHERE device_id IS NOT NULL`); n != 0 {
		t.Errorf("%d device episodes outlived their device", n)
	}
	if n := count(t, conn, `SELECT count(*) FROM alarm_episodes WHERE subject_type = 'console'`); n != 4 {
		t.Errorf("%d console episodes left, want 4", n)
	}
	if err := exec(`DELETE FROM customers WHERE id = ?`, cust); err != nil {
		t.Fatalf("deleting the customer: %v", err)
	}
	if n := count(t, conn, `SELECT count(*) FROM alarm_episodes WHERE subject_type = 'customer'`); n != 0 {
		t.Errorf("%d customer episodes outlived their customer", n)
	}
	raw, err := fs.ReadFile(Files(), "0009_console_episodes.sql")
	if err != nil || strings.Contains(string(raw), "\r") {
		t.Errorf("0009_console_episodes.sql unreadable or has CRLF line endings: %v", err)
	}
}

// A fresh database has the console subject too (the whole chain, not only the step).
func TestMigration0009FreshDatabaseAcceptsConsoleEpisodes(t *testing.T) {
	ctx := context.Background()
	_, conn := openConn(t, filepath.Join(t.TempDir(), "m.db"))
	if _, err := Apply(ctx, conn, fixedNow); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `INSERT INTO alarm_episodes (id, subject_type, alarm_type, opened_at, state_since, created_at, updated_at)
		VALUES ('01JEP00000000000000000000A', 'console', 'C07', 1750000000000, 1750000000000, 1750000000000, 1750000000000)`); err != nil {
		t.Fatalf("console episode on a fresh database: %v", err)
	}
}
