package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/c2tech-sys/cryobackup/internal/api"
	"github.com/c2tech-sys/cryobackup/internal/release"
)

// The self-update half (-releases): heartbeat, policy, the command long poll,
// GET /release and the artifact route, with the repository's own api types and
// route patterns. Unlike the real console it does what the test tells it,
// also what a hostile or broken console would do: the agent has to refuse.
//
// The test script steers it over three loopback routes and reads one:
//
//	POST /ci/offer?version=X.Y.Z[&tamper=manifest|artifact][&force=1]
//	     what GET /release answers ("" = 204). tamper=manifest changes one byte
//	     of the signed manifest, tamper=artifact one byte of the MSI (same size).
//	     force=1 offers it also to an agent that already runs it or a newer one.
//	POST /ci/hold?version=X.Y.Z    answer that agent version's heartbeats with 503 ("" = none)
//	POST /ci/command?type=T[&version=X.Y.Z]    queue check_in or update_agent
//	GET  /ci/state                 what the agent did and reported (state)
type console struct {
	token   string
	updates bool
	enrolls atomic.Int64

	releases map[string]signedRelease // by version; read-only after loadReleases

	mu     sync.Mutex
	offer  offer
	hold   string
	queue  []api.Command
	wake   chan struct{} // closed when a command is queued
	nextID int
	st     state
}

type offer struct {
	Version string `json:"version"`
	Tamper  string `json:"tamper,omitempty"`
	Force   bool   `json:"force,omitempty"`
}

// signedRelease is one release exactly as cryo-release wrote it.
type signedRelease struct {
	manifest  []byte
	signature string
	art       release.Artifact
	restic    string
	path      string // of the MSI
}

// state is GET /ci/state. Requests counts every device request by the agent
// version that sent it; Heartbeats only the accepted heartbeats.
type state struct {
	Enrolls    int64          `json:"enrolls"`
	Requests   map[string]int `json:"requests"`
	Heartbeats map[string]int `json:"heartbeats"`
	Refused    int            `json:"refused"` // heartbeats answered 503 (hold) or 400
	Checks     int            `json:"checks"`  // GET /release
	Downloads  []download     `json:"downloads"`
	Reports    []report       `json:"reports"`
	Commands   []commandState `json:"commands"`
	Pending    int            `json:"pending"` // commands queued, not fetched yet
}

type download struct {
	Version string `json:"version"`
	Name    string `json:"name"`
	Range   string `json:"range,omitempty"`
}

// report is one change of the heartbeat's Update field (accepted heartbeats
// only). Seq counts from 1.
type report struct {
	Seq          int               `json:"seq"`
	AgentVersion string            `json:"agent_version"`
	Update       *api.UpdateStatus `json:"update"` // null: nothing to report any more
}

type commandState struct {
	ID     string          `json:"id"`
	Type   string          `json:"type"`
	Status string          `json:"status"` // "" until the agent posts the result
	Result json.RawMessage `json:"result,omitempty"`
}

// loadReleases reads every *.manifest.json with its signature beside it. The
// signature is not checked here: refusing a bad one is the agent's job.
func (c *console) loadReleases(dir string) error {
	files, err := filepath.Glob(filepath.Join(dir, "*.manifest.json"))
	if err != nil {
		return err
	}
	c.releases = map[string]signedRelease{}
	for _, f := range files {
		man, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		sig, err := os.ReadFile(strings.TrimSuffix(f, ".json") + ".sig")
		if err != nil {
			return err
		}
		m, err := release.ParseManifest(man)
		if err != nil {
			return fmt.Errorf("%s: %w", filepath.Base(f), err)
		}
		art, _ := m.MSI()
		if _, dup := c.releases[m.Version]; dup {
			return fmt.Errorf("two manifests for version %s", m.Version)
		}
		c.releases[m.Version] = signedRelease{
			manifest: man, signature: strings.TrimSpace(string(sig)), art: art, restic: m.ResticVersion,
			path: filepath.Join(dir, art.Name),
		}
	}
	if len(c.releases) == 0 {
		return errors.New("-releases holds no *.manifest.json")
	}
	c.wake = make(chan struct{})
	c.st = state{
		Requests: map[string]int{}, Heartbeats: map[string]int{},
		Downloads: []download{}, Reports: []report{}, Commands: []commandState{},
	}
	return nil
}

func (c *console) updateRoutes(mux *http.ServeMux) {
	mux.HandleFunc(api.PatternHeartbeat, c.device(c.heartbeat))
	mux.HandleFunc(api.PatternPolicy, c.device(c.pullPolicy))
	mux.HandleFunc(api.PatternCommands, c.device(c.commands))
	mux.HandleFunc(api.PatternCommandResult, c.device(c.commandResult))
	mux.HandleFunc(api.PatternRelease, c.device(c.getRelease))
	mux.HandleFunc(api.PatternReleaseArtifact, c.device(c.artifact))

	mux.HandleFunc("GET /ci/state", c.ciState)
	mux.HandleFunc("POST /ci/offer", c.ciOffer)
	mux.HandleFunc("POST /ci/hold", c.ciHold)
	mux.HandleFunc("POST /ci/command", c.ciCommand)
}

// device admits only the device token of the enrollment, so an agent that lost
// its identity in an update is refused here.
func (c *console) device(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(api.HeaderAuthorization) != api.BearerPrefix+deviceToken {
			http.Error(w, "refused", http.StatusUnauthorized)
			return
		}
		version := r.Header.Get(api.HeaderAgentVersion)
		if version == "" {
			version = "unknown" // Windows PowerShell 5.1 cannot read an empty JSON name
		}
		c.mu.Lock()
		c.st.Requests[version]++
		c.mu.Unlock()
		next(w, r)
	}
}

// ---- the agent API ---------------------------------------------------------

func (c *console) heartbeat(w http.ResponseWriter, r *http.Request) {
	var hb api.HeartbeatRequest
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, api.MaxHeartbeatBody)).Decode(&hb)
	if err == nil {
		err = hb.Validate()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		c.st.Refused++
		log.Printf("fakeconsole: heartbeat refused: %v", err)
		http.Error(w, "invalid heartbeat", http.StatusBadRequest)
		return
	}
	if c.hold != "" && hb.AgentVersion == c.hold {
		c.st.Refused++
		w.Header().Set(api.HeaderRetryAfter, "5")
		http.Error(w, "held", http.StatusServiceUnavailable)
		return
	}
	c.st.Heartbeats[hb.AgentVersion]++
	c.recordLocked(hb.AgentVersion, hb.Update)
	writeJSON(w, api.HeartbeatResponse{ServerTime: time.Now(), PolicyETag: policyETag, CommandsPending: len(c.queue) > 0})
}

// recordLocked keeps an update report that differs from the last one.
func (c *console) recordLocked(version string, u *api.UpdateStatus) {
	var last report
	if n := len(c.st.Reports); n > 0 {
		last = c.st.Reports[n-1]
	}
	if last.Seq == 0 && u == nil || last.Seq > 0 && last.AgentVersion == version && sameStatus(last.Update, u) {
		return
	}
	c.st.Reports = append(c.st.Reports, report{Seq: last.Seq + 1, AgentVersion: version, Update: u})
	if u == nil {
		log.Printf("fakeconsole: agent %s: no update to report", version)
		return
	}
	exit := ""
	if u.InstallExitCode != nil {
		exit = " msiexec=" + strconv.Itoa(*u.InstallExitCode)
	}
	log.Printf("fakeconsole: agent %s: update %s %s %s attempt=%d%s", version, u.TargetVersion, u.State, u.Reason, u.Attempt, exit)
}

func sameStatus(a, b *api.UpdateStatus) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}

func (c *console) pullPolicy(w http.ResponseWriter, r *http.Request) {
	w.Header().Set(api.HeaderETag, policyETag)
	if r.Header.Get(api.HeaderIfNoneMatch) == policyETag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	p := c.policy()
	p.ServerTime = time.Now()
	writeJSON(w, p)
}

func (c *console) commands(w http.ResponseWriter, r *http.Request) {
	secs, _ := strconv.Atoi(r.URL.Query().Get(api.QueryWait))
	wait := min(time.Duration(max(secs, 0))*time.Second, api.CommandsLongPollMax)
	timeout := time.NewTimer(wait)
	defer timeout.Stop()
	for {
		c.mu.Lock()
		cmds, wake := c.queue, c.wake
		c.queue = nil
		c.mu.Unlock()
		if len(cmds) > 0 {
			writeJSON(w, api.CommandsResponse{Commands: cmds, ServerTime: time.Now()})
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-timeout.C:
			writeJSON(w, api.CommandsResponse{Commands: []api.Command{}, ServerTime: time.Now()})
			return
		case <-wake:
		}
	}
}

func (c *console) commandResult(w http.ResponseWriter, r *http.Request) {
	var res api.CommandResultRequest
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, api.MaxCommandResultBody)).Decode(&res)
	if err == nil {
		err = res.Validate()
	}
	if err != nil {
		http.Error(w, "invalid result", http.StatusBadRequest)
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range c.st.Commands {
		if c.st.Commands[i].ID == r.PathValue(api.PathValueID) {
			c.st.Commands[i].Status, c.st.Commands[i].Result = string(res.Status), res.Result
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (c *console) getRelease(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	c.st.Checks++
	o := c.offer
	c.mu.Unlock()
	rel, ok := c.releases[o.Version]
	if ok && !o.Force {
		// The real console's rule: nothing for an agent that runs it already.
		cur, err1 := release.ParseVersion(r.URL.Query().Get(api.QueryCurrentVersion))
		tgt, err2 := release.ParseVersion(o.Version)
		ok = err1 == nil && err2 == nil && release.Compare(tgt, cur) > 0
	}
	if !ok {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	man := rel.manifest
	if o.Tamper == tamperManifest {
		man = flipByte(man)
	}
	writeJSON(w, api.ReleaseResponse{Version: o.Version, Channel: api.ChannelPilot, ResticVersion: rel.restic,
		Manifest: man, Signature: rel.signature})
}

// artifact serves an MSI with Range support, like the real console.
func (c *console) artifact(w http.ResponseWriter, r *http.Request) {
	version, name := r.PathValue(api.PathValueVersion), r.PathValue(api.PathValueName)
	rel, ok := c.releases[version]
	if !ok || rel.art.Name != name {
		http.NotFound(w, r)
		return
	}
	b, err := os.ReadFile(rel.path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	c.mu.Lock()
	c.st.Downloads = append(c.st.Downloads, download{Version: version, Name: name, Range: r.Header.Get("Range")})
	tamper := c.offer.Tamper == tamperArtifact && c.offer.Version == version
	c.mu.Unlock()
	if tamper {
		b = flipByte(b)
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(b))
}

const (
	tamperManifest = "manifest"
	tamperArtifact = "artifact"
)

// flipByte returns a copy of b with one bit of its middle byte changed.
func flipByte(b []byte) []byte {
	out := bytes.Clone(b)
	out[len(out)/2] ^= 1
	return out
}

// ---- the test script's side --------------------------------------------------

func (c *console) ciState(w http.ResponseWriter, _ *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.st.Enrolls, c.st.Pending = c.enrolls.Load(), len(c.queue)
	writeJSON(w, c.st)
}

func (c *console) ciOffer(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	o := offer{Version: q.Get("version"), Tamper: q.Get("tamper"), Force: q.Get("force") == "1"}
	if _, ok := c.releases[o.Version]; o.Version != "" && !ok {
		http.Error(w, "no such release", http.StatusBadRequest)
		return
	}
	if o.Tamper != "" && o.Tamper != tamperManifest && o.Tamper != tamperArtifact {
		http.Error(w, "unknown tamper", http.StatusBadRequest)
		return
	}
	c.mu.Lock()
	c.offer = o
	c.mu.Unlock()
	writeJSON(w, o)
}

func (c *console) ciHold(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	c.hold = r.URL.Query().Get("version")
	c.mu.Unlock()
	writeJSON(w, struct{}{})
}

func (c *console) ciCommand(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	now := time.Now().UTC()
	cmd := api.Command{Type: api.CommandType(q.Get("type")), CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
	if v := q.Get("version"); v != "" {
		cmd.Params, _ = json.Marshal(api.UpdateAgentParams{Version: v})
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	cmd.ID = fmt.Sprintf("01JB%022d", c.nextID+1) // a canonical ULID, unique in this run
	if err := cmd.Validate(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	c.nextID++
	c.queue = append(c.queue, cmd)
	c.st.Commands = append(c.st.Commands, commandState{ID: cmd.ID, Type: string(cmd.Type)})
	close(c.wake)
	c.wake = make(chan struct{})
	writeJSON(w, map[string]string{"id": cmd.ID})
}
