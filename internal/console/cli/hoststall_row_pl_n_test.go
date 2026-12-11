package cli

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/config"
)

// PL-N wiring: serve hands the host-stall detector's line to the admin API and to the pages' API, so the
// "host" row of the System health page reads what the banner reads; fixtures mode hands none.

func TestHostStallReachesTheSystemHealthRow(t *testing.T) {
	app := hostStallServeApp(t)
	if app.Admin.HostLine == nil {
		t.Fatal("serve built the admin API without the host-stall line")
	}
	started, _ := hostSeams(app)
	base := r3Serve(t, app)
	b := r3SignIn(t, app, base)
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("Run never started the host-stall detector")
	}
	row := regexp.MustCompile(`(?s)<tr id="comp-host" class="comp">.*?</tr>`)
	var got string
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(25 * time.Millisecond) {
		res, body := b.do("GET", "/system", nil)
		if res.StatusCode != 200 {
			t.Fatalf("GET /system: %d %.200s", res.StatusCode, body)
		}
		if got = row.FindString(body); strings.Contains(got, "The host stalled 40 s at") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the System page's host row never showed the stall: %.600s", got)
		}
	}
	if !strings.Contains(got, "1 stall in 24 h") || !strings.Contains(got, "WARNING") {
		t.Fatalf("host row after one stall: %s", got)
	}
}

func TestFixturesModeHandsNoHostLineToTheAdminAPI(t *testing.T) {
	fcfg := config.Default()
	fcfg.Resolve()
	fcfg.Fixtures = true
	fcfg.AdminListen = "127.0.0.1:0"
	fapp, err := Build(context.Background(), fcfg, BuildOptions{FixturesPassword: "fixtures-pass-1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fapp.Close)
	if fapp.Admin.HostLine != nil {
		t.Fatal("fixtures mode has no detector, and the admin API was handed a host line")
	}
}
