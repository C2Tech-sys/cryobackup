package ui

import (
	"strings"
	"testing"

	"github.com/c2tech-sys/cryobackup/internal/console/adminapi"
)

// ADR 0037: a heartbeat ping withheld because alert e-mail fails shows its class on the System page,
// as evaluator_unhealthy does, so the operator sees why the outside monitor is alarming.
func TestADR37SystemPageShowsMailFailingClass(t *testing.T) {
	t.Parallel()
	e, _ := newM3Env(t)
	e.login()
	last := e.now.Add(-60 * 1e9)
	e.canned(map[string]any{
		"/api/v1/system/health": adminapi.SystemHealthResponse{StampJSON: adminapi.StampJSON{ComputedAt: e.now, LoadedAt: e.now, Complete: true}, Overall: "ok",
			Components: []adminapi.SystemComponentJSON{{ID: "jobs", Label: "Background jobs", Status: "ok", Banners: []string{}}}},
		"/api/v1/system/jobs": adminapi.JobListResponse{ComputedAt: e.now, Jobs: []adminapi.JobJSON{
			{Name: "healthcheck-ping", Registered: true, Status: "error", LastErrorClass: "mail_failing", LastFinishedAt: &last, NextDueAt: &last},
		}},
	})
	row := r4Row(t, e.page("/system", 200), "job-healthcheck-ping")
	if !strings.Contains(row, "mail_failing") || strings.Contains(row, withheld) {
		t.Errorf("the ping row does not show its class:\n%s", row)
	}
}
