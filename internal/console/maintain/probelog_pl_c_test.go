package maintain

import (
	"strings"
	"testing"

	"github.com/c2tech-sys/cryobackup/internal/console/adminpath"
)

// PL-C item 3 (lab step 12 journal: two cat config runs back to back every minute). The cause is
// not a double probe: one storage probe is two restic runs, `list keys --no-lock` and `cat config`,
// and both were logged as kind=cat_config. The list is now logged as list_keys.

// TestPLCOneStorageProbeIsTwoResticRunsLoggedByTheirOwnKind: one CatConfig of the probe repository
// runs exactly two restic commands, and the journal names them differently. Without the change both
// "restic run finished" lines said kind cat_config.
func TestPLCOneStorageProbeIsTwoResticRunsLoggedByTheirOwnKind(t *testing.T) {
	e := newTenv(t, []fakeRule{{Cmd: "list", Stdout: "inline:0123abcd\n"}, {Cmd: "cat", Stdout: "cat_config.json"}}, nil)
	e.withProbeKey()
	if _, err := e.w.CatConfig(e.ctx, adminpath.DeviceRequest{DeviceID: adminpath.ProbeRepoID}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(e.argsOf(), ","); got != "list keys,cat" {
		t.Fatalf("restic calls = %s, want the list then the cat config of one probe", got)
	}
	var kinds []string
	for _, line := range strings.Split(e.logs.String(), "\n") {
		if !strings.Contains(line, `"msg":"restic run finished"`) {
			continue
		}
		for _, k := range []string{"list_keys", "cat_config"} {
			if strings.Contains(line, `"kind":"`+k+`"`) {
				kinds = append(kinds, k)
			}
		}
	}
	if strings.Join(kinds, ",") != "list_keys,cat_config" {
		t.Fatalf("logged kinds = %v, want [list_keys cat_config]:\n%s", kinds, e.logs.String())
	}
}

// TestPLCDeviceCatConfigStaysCatConfig: a device's own cat config (escrow verification, enrollment)
// keeps the kind it always had.
func TestPLCDeviceCatConfigStaysCatConfig(t *testing.T) {
	e := newTenv(t, []fakeRule{{Cmd: "cat", Stdout: "cat_config.json"}}, nil)
	if _, err := e.w.CatConfig(e.ctx, dev(e.esc)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(e.logs.String(), `"kind":"cat_config"`) || strings.Contains(e.logs.String(), "list_keys") {
		t.Fatalf("a device's cat config was relabelled:\n%s", e.logs.String())
	}
}
