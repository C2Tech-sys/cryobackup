package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// PL-M: host_stall.threshold_s defaults to 30, is validated against a floor of twice the wake interval, and
// has its environment override.
func TestHostStallThresholdDefaultFloorAndEnv(t *testing.T) {
	if d := Default(); d.HostStall.ThresholdS != 30 || DefaultHostStallThresholdS != 30 {
		t.Fatalf("default %+v", d.HostStall)
	}
	if HostStallMinThresholdS != 2*HostStallIntervalS {
		t.Fatalf("floor %d is not twice the %d s interval", HostStallMinThresholdS, HostStallIntervalS)
	}
	base := func() Config {
		c := Default()
		c.DBPath, c.MasterKeyPath, c.InsecureHTTPLab, c.AgentListen = "x.db", "mk", true, "127.0.0.1:8443"
		return c
	}
	if err := base().Validate(); err != nil {
		t.Fatalf("base: %v", err)
	}
	for _, c := range []struct {
		s  int
		ok bool
	}{
		{HostStallMinThresholdS - 1, false}, {0, false}, {-1, false},
		{HostStallMinThresholdS, true}, {30, true}, {HostStallMaxThresholdS, true}, {HostStallMaxThresholdS + 1, false},
	} {
		cfg := base()
		cfg.HostStall.ThresholdS = c.s
		err := cfg.Validate()
		if (err == nil) != c.ok {
			t.Errorf("threshold_s %d: %v, want ok=%v", c.s, err, c.ok)
		}
		if err != nil && !strings.Contains(err.Error(), "host_stall.threshold_s must be between 10 and 3600") {
			t.Errorf("threshold_s %d: the refusal does not name the key and its bounds: %v", c.s, err)
		}
	}
	cfg := base()
	if err := ApplyEnv(&cfg, func(k string) string {
		if k == "CRYO_HOST_STALL_THRESHOLD_S" {
			return "90"
		}
		return ""
	}); err != nil || cfg.HostStall.ThresholdS != 90 {
		t.Fatalf("env override: %v, %+v", err, cfg.HostStall)
	}
}

// A config file without the key keeps the default (the file is decoded over Default()); one that sets it is read.
func TestHostStallThresholdFromFile(t *testing.T) {
	dir := t.TempDir()
	read := func(body string) Config {
		t.Helper()
		p := filepath.Join(dir, "c.json")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		c, err := Read(p, func(string) string { return "" })
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	if c := read(`{}`); c.HostStall.ThresholdS != 30 {
		t.Fatalf("absent key: %d, want the default 30", c.HostStall.ThresholdS)
	}
	if c := read(`{"host_stall": {"threshold_s": 45}}`); c.HostStall.ThresholdS != 45 {
		t.Fatalf("set key: %d", c.HostStall.ThresholdS)
	}
}
