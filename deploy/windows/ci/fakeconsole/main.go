// Command fakeconsole is the stand-in console of the MSI smoke test
// (deploy/windows/ci/smoke.ps1) and of the self-update test
// (deploy/windows/ci/selfupdate.ps1), on a CI runner with no real console. It
// listens on loopback only, plain http (the MSI is installed with
// CRYO_INSECURE_LAB=1 against it). Never for real use.
//
//	fakeconsole -listen 127.0.0.1:18080
//	fakeconsole -listen 127.0.0.1:18080 -releases dist\selfupdate
//
// It answers POST /enroll for one token with a complete, valid enrollment.
// Without -releases every other agent route is 503: an MSI installed with TOKEN
// and SERVER can enroll and its service can start, no more. With -releases it
// also serves the part of the agent API a self-update uses (update.go).
//
// The token is read from $CRYO_FAKE_TOKEN (not argv, which other processes can
// read).
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/api"
	"github.com/c2tech-sys/cryobackup/internal/policy"
)

// DeviceID is the device id every enrollment gets.
const DeviceID = "01JB0000000000000000000M51"

const (
	deviceToken = "smoke-device-token"
	policyETag  = `"e1"`
)

func main() {
	listen := flag.String("listen", "127.0.0.1:18080", "loopback address to listen on")
	releases := flag.String("releases", "", "folder with signed releases (<stem>.manifest.json, <stem>.manifest.sig, the MSI): serve the self-update routes too")
	flag.Parse()
	token := os.Getenv("CRYO_FAKE_TOKEN")
	if token == "" {
		log.Fatal("fakeconsole: CRYO_FAKE_TOKEN is not set")
	}
	host, _, err := net.SplitHostPort(*listen)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		log.Fatal("fakeconsole: -listen must be a loopback address")
	}
	h, err := newConsole(token, *releases)
	if err != nil {
		log.Fatal("fakeconsole: ", err)
	}
	srv := &http.Server{Addr: *listen, Handler: h, ReadHeaderTimeout: 10 * time.Second}
	log.Printf("fakeconsole: listening on %s", *listen)
	log.Fatal(srv.ListenAndServe())
}

// newConsole builds the handler. releases "" is the smoke test's console.
func newConsole(token, releases string) (http.Handler, error) {
	c := &console{token: token, updates: releases != ""}
	mux := http.NewServeMux()
	mux.HandleFunc(api.RouteEnroll, c.enroll)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, "ok %d\n", c.enrolls.Load())
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "fake console", http.StatusServiceUnavailable)
	})
	if c.updates {
		if err := c.loadReleases(releases); err != nil {
			return nil, err
		}
		c.updateRoutes(mux)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(api.HeaderServerTime, api.FormatServerTime(time.Now()))
		mux.ServeHTTP(w, r)
	}), nil
}

func (c *console) enroll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.Header.Get(api.HeaderAuthorization) != api.BearerPrefix+c.token {
		http.Error(w, "refused", http.StatusUnauthorized)
		return
	}
	c.enrolls.Add(1)
	writeJSON(w, api.EnrollResponse{
		DeviceID: DeviceID, CustomerID: "01JB0000000000000000000C01", DeviceToken: deviceToken, Custody: api.CustodyEscrowed,
		Gateway:      api.Gateway{URL: "http://127.0.0.1:1", Username: DeviceID, Password: "smoke-gateway-password"},
		RepoPassword: "smoke-repo-password",
		Policy:       c.policy(),
		ServerTime:   time.Now(),
	})
}

// policy is the one policy every device gets. With the update routes on it is
// paused: a new device's first backup is due at once, and an agent installs
// nothing while a backup runs or is due within 30 minutes.
func (c *console) policy() api.PolicyResponse {
	pol := policy.Default(policy.ClassDesktop)
	pol.Selection.Roots, pol.Selection.Presets = []string{`C:\cryo-smoke-nothing-here`}, []string{}
	return api.PolicyResponse{Policy: pol, PolicyID: "01JB0000000000000000000P01", Version: 1, ETag: policyETag, Paused: c.updates}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", api.ContentTypeJSON)
	_ = json.NewEncoder(w).Encode(v)
}
