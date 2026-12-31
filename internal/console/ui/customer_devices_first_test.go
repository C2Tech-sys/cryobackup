package ui

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// ADR 0047: the customer page opens on the customer's devices, with its facts and contacts under them.
func TestADR47_TheCustomerPageOpensOnItsDevices(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.login()
	id := e.customerID("Summit Eye Care")
	page := e.page("/customers/"+id, 200)
	mustContain(t, "customer", page, `href="/customers/`+id+`" aria-current="page">Devices`, `id="devresults"`, "Facts", "Contacts", "Dana Whitfield")
	for _, gone := range []string{">Overview<", "Needs attention", "Delete customer"} {
		if strings.Contains(page, gone) {
			t.Errorf("the customer page still shows %q", gone)
		}
	}
	if d, f := strings.Index(page, `id="devresults"`), strings.Index(page, `id="h-cfacts"`); d < 0 || f < d {
		t.Errorf("the devices must come before the facts (devices at %d, facts at %d)", d, f)
	}
	// The first address and the one of the table's filters are the same page.
	first, tab := hostRows(page), hostRows(e.page("/customers/"+id+"/devices", 200))
	if len(first) == 0 || strings.Join(first, " ") != strings.Join(tab, " ") {
		t.Errorf("/customers/{id} lists %v, /devices lists %v", first, tab)
	}
	// Worst first, as the "Needs attention" list was: the device that is fine comes last.
	if first[0] != "FRONTDESK-02" || first[len(first)-1] != "DR-OFFICE-PC" {
		t.Errorf("the rows run from %s to %s, want the identity conflict first and the healthy device last", first[0], first[len(first)-1])
	}
	// Deleting moved to Settings.
	mustContain(t, "settings", e.page("/customers/"+id+"/settings", 200), "Delete customer")
	if res, _ := e.do("GET", "/customers/"+id+"?sort=colour", nil); res.StatusCode != 400 {
		t.Errorf("a bad filter on the customer page: %d", res.StatusCode)
	}
}

// Review pictures, not a gate (CRYO_SHOTS).
func TestADR47_Screenshots(t *testing.T) {
	t.Parallel()
	dir := os.Getenv("CRYO_SHOTS")
	if dir == "" {
		t.Skip("CRYO_SHOTS names no directory: the screenshots are for review, not a gate")
	}
	e := newEnv(t)
	e.login()
	for name, path := range map[string]string{
		"customer":         "/customers/" + e.customerID("Summit Eye Care"),
		"customer-healthy": "/customers/" + e.customerID("Northwind Dental"),
		"customer-missing": "/customers/" + e.customerID("Blue Ridge Accounting"),
		"settings-delete":  "/customers/" + e.customerID("Summit Eye Care") + "/settings",
	} {
		e.screenshot(t, path, "dark", 1360, 2400, filepath.Join(dir, name+"-1360.png"), "")
		if name == "customer" {
			e.screenshot(t, path, "light", 1360, 2400, filepath.Join(dir, name+"-light-1360.png"), "")
			e.screenshot(t, path, "dark", 390, 3600, filepath.Join(dir, name+"-"+strconv.Itoa(390)+".png"), "")
		}
	}
}

var hostRowRE = regexp.MustCompile(`<td class="dev-cell"><a class="hostname" href="/devices/[^"]+">([^<]+)</a>`)

// hostRows are the host names of the page's device table, top to bottom.
func hostRows(html string) []string {
	var out []string
	for _, m := range hostRowRE.FindAllStringSubmatch(html, -1) {
		out = append(out, m[1])
	}
	return out
}
