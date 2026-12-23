package adminapi

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/console/store"
)

// A Retry update repeated with its Idempotency-Key is answered with the first retry's command
// (200) before the block is judged, with or without the version, so a client whose first answer
// was lost does not read a queued retry as "not blocked". A new key after the retry is still a 409;
// the same key naming another version is refused; and a replay never clears a newer block.
func TestDeviceRetryReplaysItsIdempotencyKey(t *testing.T) {
	e := newEnv(t, updatesOn...)
	owner := e.login("admin", pw)
	dev := e.dev.ID
	base := "/api/v1/devices/" + dev + "/update"
	e.pin(dev, "1.5.0")
	e.rollBack(dev, "1.5.0")

	res, body := e.req("POST", base+"/retry", owner, RetryRequest{Version: "1.5.0"}, "Idempotency-Key", "retry-1")
	if res.StatusCode != http.StatusCreated {
		t.Fatalf("retry: %d %s", res.StatusCode, body)
	}
	first := decode[RetryResponse](t, body)
	if !first.Unblocked || first.Version != "1.5.0" {
		t.Fatalf("retry %+v", first)
	}
	for _, req := range []any{RetryRequest{Version: "1.5.0"}, nil, RetryRequest{IdempotencyKey: "retry-1"}} {
		hdr := []string{"Idempotency-Key", "retry-1"}
		if _, inBody := req.(RetryRequest); inBody && req.(RetryRequest).IdempotencyKey != "" {
			hdr = nil
		}
		res, body = e.req("POST", base+"/retry", owner, req, hdr...)
		if res.StatusCode != http.StatusOK {
			t.Fatalf("replay %+v: %d %s, want 200", req, res.StatusCode, body)
		}
		if got := decode[RetryResponse](t, body); got.ID != first.ID || got.Version != "1.5.0" || got.Unblocked {
			t.Fatalf("replay %+v: %+v, want command %s, unblocked false", req, got, first.ID)
		}
	}
	if n := len(e.auditOf("device.update.retry", dev)); n != 1 {
		t.Errorf("%d device.update.retry rows after the replays, want 1", n)
	}
	// The same key naming another version is not a replay: it is refused (an unregistered version
	// by the store's check of it, a registered one by the reused key), never answered as a retry.
	if res, body = e.req("POST", base+"/retry", owner, RetryRequest{Version: "1.4.9"}, "Idempotency-Key", "retry-1"); res.StatusCode != http.StatusBadRequest && res.StatusCode != http.StatusConflict {
		t.Fatalf("same key, other version: %d %s", res.StatusCode, body)
	}
	// A new key after the retry: nothing is blocked any more.
	b := e.wantStatus("POST", base+"/retry", owner, RetryRequest{Version: "1.5.0", IdempotencyKey: "retry-2"}, http.StatusConflict)
	if _, reason, _ := m4Reason(t, b); reason != "not_blocked" {
		t.Fatalf("a new key after the retry: %s", b)
	}
	// A new rollback blocks 1.5.0 again; a replay of the old key answers the old command and leaves
	// the new block in place.
	if out, err := e.st.AgentRecordUpdateStatus(context.Background(), dev, store.UpdateReport{TargetVersion: "1.5.0", State: "rolled_back",
		Reason: "install_failed", Attempt: 2, Since: e.clk.Now().Add(-time.Minute)}); err != nil || !out.Blocked {
		t.Fatalf("second rollback: %+v %v", out, err)
	}
	res, body = e.req("POST", base+"/retry", owner, nil, "Idempotency-Key", "retry-1")
	if res.StatusCode != http.StatusOK || decode[RetryResponse](t, body).ID != first.ID {
		t.Fatalf("replay after a new rollback: %d %s", res.StatusCode, body)
	}
	if u := decode[DeviceUpdateResponse](t, e.wantStatus("GET", base, owner, nil, 200)); len(u.Blocked) != 1 || u.Held != store.HeldPinBlocked {
		t.Fatalf("a replay cleared the new block: %+v", u)
	}
}

// A bad pin names the request's field, "version", not the store's column.
func TestDevicePinErrorNamesTheVersionField(t *testing.T) {
	e := newEnv(t, updatesOn...)
	owner := e.login("admin", pw)
	for _, v := range []string{"9.9.9", "latest"} {
		b := string(e.wantStatus("PUT", "/api/v1/devices/"+e.dev.ID+"/update/pin", owner, PinRequest{Version: v}, http.StatusBadRequest))
		if !strings.Contains(b, `"field":"version"`) || strings.Contains(b, "target_version") {
			t.Errorf("pin %q: %s", v, b)
		}
	}
}
