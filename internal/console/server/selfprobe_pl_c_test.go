package server

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/api"
	"github.com/c2tech-sys/cryobackup/internal/console/probe"
	"github.com/c2tech-sys/cryobackup/internal/logx"
)

// PL-C item 2 (ADR 0013): the console's own probe asks for the agent policy without a
// token every few minutes. The access-log line of that request carries self_probe=true so
// that an operator does not read its 401 as a stray agent or a credential attack. Any other
// request carries no such attribute, and the probe's line is logged either way (the
// User-Agent is forgeable, so it is a label and never a reason to drop the line).

func accessLogLine(t *testing.T, userAgent string) string {
	t.Helper()
	var buf bytes.Buffer
	h := withAccessLog(logx.New(&buf, logx.LevelInfo), time.Now)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	req := httptest.NewRequest(http.MethodGet, api.RoutePolicy, nil)
	if userAgent != "" {
		req.Header.Set("User-Agent", userAgent)
	}
	h.ServeHTTP(httptest.NewRecorder(), req)
	return buf.String()
}

func TestAccessLogLabelsTheSelfProbe(t *testing.T) {
	line := accessLogLine(t, probe.SelfProbeUserAgent)
	if !strings.Contains(line, `"msg":"request"`) || !strings.Contains(line, `"status":401`) {
		t.Fatalf("the probe's request was not logged as usual: %q", line)
	}
	if !strings.Contains(line, `"self_probe":true`) {
		t.Fatalf("the probe's access line has no self_probe label: %q", line)
	}
	if strings.Contains(line, probe.SelfProbeUserAgent) {
		t.Fatalf("the User-Agent itself was logged: %q", line)
	}
}

func TestAccessLogLeavesOtherRequestsUnlabelled(t *testing.T) {
	for _, ua := range []string{"", "curl/8.5.0", "cryo-agent/1.0", "cryo-console-self-probe-x", strings.ToUpper(probe.SelfProbeUserAgent)} {
		line := accessLogLine(t, ua)
		if !strings.Contains(line, `"msg":"request"`) {
			t.Fatalf("UA %q: the request was not logged: %q", ua, line)
		}
		if strings.Contains(line, "self_probe") {
			t.Fatalf("UA %q was labelled as the self probe: %q", ua, line)
		}
	}
}
