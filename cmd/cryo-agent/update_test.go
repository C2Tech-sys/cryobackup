package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/c2tech-sys/cryobackup/internal/agent/config"
	"github.com/c2tech-sys/cryobackup/internal/agent/service"
	"github.com/c2tech-sys/cryobackup/internal/agent/updater"
)

// The self-update's task subcommands refuse update folders that are not
// verified as SYSTEM + Administrators only: they run what those folders
// name as SYSTEM.
func TestUpdateTaskSubcommandsRefuseAnUnverifiedStateDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	ran := false
	swap(t, &verifyUpdateDir, func(string) error { return config.ErrStateUntrusted })
	swap(t, &runUpdateInstall, func(context.Context, updater.InstallOptions) error { ran = true; return nil })
	swap(t, &runUpdateGuard, func(context.Context, updater.InstallOptions) (updater.GuardOutcome, error) {
		ran = true
		return updater.GuardNothing, nil
	})
	for _, name := range []string{"update-install", "update-guard"} {
		code, _, errs := do(name, "--state-dir", dir)
		if code != exitConfig || !strings.Contains(errs, "refused") || ran {
			t.Fatalf("%s on an unverified directory: %d %q (ran %v)", name, code, errs, ran)
		}
	}
}

func TestUpdateTaskSubcommandsWiring(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	l := config.Layout{Root: dir}
	for _, d := range append([]string{dir}, l.Children()...) {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	var checked []string
	var got updater.InstallOptions
	swap(t, &verifyUpdateDir, func(p string) error { checked = append(checked, p); return nil })
	swap(t, &openEventLog, func() (*service.EventLog, error) { return nil, errors.New("test: no event log") })
	swap(t, &runUpdateInstall, func(_ context.Context, o updater.InstallOptions) error { got = o; return nil })
	swap(t, &runUpdateGuard, func(_ context.Context, o updater.InstallOptions) (updater.GuardOutcome, error) {
		got = o
		return updater.GuardFailed, errors.New("rollback failed at reinstall")
	})
	if code, _, errs := do("update-install", "--state-dir", dir); code != exitOK {
		t.Fatalf("update-install: %d %q", code, errs)
	}
	if got.Paths.Layout.Root != dir || got.Runner == nil || got.Tasks == nil || got.Service == nil {
		t.Fatalf("install options %+v", got)
	}
	if len(checked) != 5 || checked[0] != dir || checked[1] != l.UpdateDir() {
		t.Fatalf("verified %q", checked)
	}
	code, _, errs := do("update-guard", "--state-dir", dir)
	if code != exitConfig || !strings.Contains(errs, "failed") {
		t.Fatalf("a failed guard run: %d %q", code, errs)
	}
	if _, err := os.Stat(filepath.Join(l.LogsDir(), "update-tasks.log")); err != nil {
		t.Fatalf("the task log: %v", err)
	}
}
