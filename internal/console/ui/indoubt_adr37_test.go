package ui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// FleetView.InDoubt (ADR 0037 decision 3) is for the alarm evaluator only: no page, API response,
// stream event, digest or mail line may carry it. The view is never serialized as a whole (handlers
// copy the fields they show), so the guard is that nothing that renders reads the field: only
// internal/state declares it, internal/console/health fills it, and notify's console_adr37.go decides
// with it. A new reader outside those fails here and must be a deliberate decision.
func TestInDoubtIsReadOnlyByTheAlarmEvaluator(t *testing.T) {
	root := filepath.Join("..", "..", "..") // the repository
	allowed := map[string]bool{
		filepath.Join("internal", "state", "doc.go"):                        true,
		filepath.Join("internal", "state", "banners.go"):                    true,
		filepath.Join("internal", "state", "result.go"):                     true,
		filepath.Join("internal", "state", "evaluate.go"):                   true,
		filepath.Join("internal", "console", "health", "health.go"):         true,
		filepath.Join("internal", "console", "notify", "console_adr37.go"):  true,
		filepath.Join("internal", "console", "notify", "doc.go"):            true,
		filepath.Join("internal", "console", "cli", "workermode.go"):        true,
		filepath.Join("internal", "console", "health", "hoststall_pl_m.go"): true,
		filepath.Join("internal", "console", "health", "endpoint.go"):       true,
		filepath.Join("internal", "console", "health", "purge_adr19.go"):    true,
	}
	var seen int
	err := filepath.WalkDir(filepath.Join(root, "internal"), func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		switch filepath.Ext(path) {
		case ".go", ".tmpl", ".html", ".js", ".json", ".md":
		default:
			return nil
		}
		if strings.HasSuffix(path, "_test.go") {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !strings.Contains(string(b), "InDoubt") {
			return nil
		}
		seen++
		rel, _ := filepath.Rel(root, path)
		if !allowed[rel] {
			t.Errorf("%s mentions InDoubt: a page, response or message must not carry it", rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if seen == 0 {
		t.Fatal("found no mention of InDoubt at all: the walk is looking in the wrong place")
	}
}
