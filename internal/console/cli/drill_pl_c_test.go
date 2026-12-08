package cli

import (
	"path/filepath"
	"strings"
	"testing"
)

// PL-C item 4 (step 14 drill, 2026-12-07).

// TestSelfBackupRestoreNextStepsFollowTheMode: a restore run with --drill (or CRYO_DRILL) prints the
// drill's next steps, a plain restore the production rebuild's. Without the change the drill run printed
// the production steps: start rclone-gateway, copy TLS keys and the mail password file, "devices enrolled
// since are refused".
func TestSelfBackupRestoreNextStepsFollowTheMode(t *testing.T) {
	for _, config := range []bool{true, false} {
		drill := selfRestoreNextFor(true, config)
		prod := selfRestoreNextFor(false, config)
		if drill == prod {
			t.Fatalf("config=%v: --drill prints the production steps", config)
		}
		for _, want := range []string{
			"DRILL", `"drill": true`, "WARN drill on: drill copy", "systemctl start cryo-maintain cryo-console",
			"Do NOT start rclone-gateway", "127.0.0.1", "Destroy the VM", "console-disaster-recovery.md section 5",
		} {
			if !strings.Contains(drill, want) {
				t.Errorf("config=%v: the drill steps do not say %q:\n%s", config, want, drill)
			}
		}
		for _, bad := range []string{"systemctl start cryo-console cryo-maintain rclone-gateway", "systemctl stop", "Lost (ADR 0029)", "issue them again"} {
			if strings.Contains(drill, bad) {
				t.Errorf("config=%v: the drill steps carry the production line %q:\n%s", config, bad, drill)
			}
		}
		if !strings.Contains(prod, "systemctl start cryo-console cryo-maintain rclone-gateway") || strings.Contains(prod, "DRILL") {
			t.Errorf("config=%v: the production steps changed:\n%s", config, prod)
		}
	}
	if !strings.Contains(selfRestoreNextFor(true, true), "config.json -> /etc/cryobackup/config.json") ||
		!strings.Contains(selfRestoreNextFor(true, false), "config.json was not in this snapshot") {
		t.Fatal("the drill steps ignore whether config.json was in the snapshot")
	}
}

// TestDoctorDrillDoesNotFailTheMailPasswordFile: a drill copy sends no mail, and the production password
// file is not on the drill VM. doctor says NOT CHECKED for it (as for the relay), never FAIL; a production
// config with the same missing file still FAILs.
func TestDoctorDrillDoesNotFailTheMailPasswordFile(t *testing.T) {
	missing := func(t *testing.T) map[string]any {
		blk := smtpBlock(t, mailPassMarker)
		blk["password_file"] = filepath.Join(t.TempDir(), "absent")
		return blk
	}
	t.Run("drill", func(t *testing.T) {
		cfgPath, _ := doctorRig(t)
		setConfig(t, cfgPath, map[string]any{"smtp": missing(t), "drill": true})
		_, out, _ := run(t, "", "doctor", "--config", cfgPath)
		noLeak(t, out)
		lines := mailLines(out)
		if !strings.Contains(lines, doctorLine("NOT CHECKED", "mail password file")) || strings.Contains(lines, doctorLine("FAIL", "mail password file")) {
			t.Fatalf("drill: the password file line:\n%s", lines)
		}
		if !strings.Contains(lines, doctorLine("NOT CHECKED", "mail relay")) || !strings.Contains(lines, "drill copy") {
			t.Fatalf("drill: the relay line:\n%s", lines)
		}
	})
	t.Run("production", func(t *testing.T) {
		cfgPath, _ := doctorRig(t)
		setConfig(t, cfgPath, map[string]any{"smtp": missing(t)})
		_, out, _ := run(t, "", "doctor", "--config", cfgPath)
		if lines := mailLines(out); !strings.Contains(lines, doctorLine("FAIL", "mail password file")) {
			t.Fatalf("production: a missing password file did not FAIL:\n%s", lines)
		}
	})
	t.Run("drill with a usable file", func(t *testing.T) {
		cfgPath, _ := doctorRig(t)
		setConfig(t, cfgPath, map[string]any{"smtp": smtpBlock(t, mailPassMarker), "drill": true})
		_, out, _ := run(t, "", "doctor", "--config", cfgPath)
		lines := mailLines(out)
		if strings.Contains(lines, doctorLine("FAIL", "mail")) {
			t.Fatalf("drill with a usable file:\n%s", lines)
		}
	})
}
