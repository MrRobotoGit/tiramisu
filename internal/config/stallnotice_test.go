package config

import (
	"os"
	"testing"
)

func TestStallNoticeOffByDefault(t *testing.T) {
	for doc, want := range map[string]bool{`{}`: false, `{"stall_notice": false}`: false, `{"stall_notice": true}`: true} {
		cfg, err := applyDocument([]byte(doc))
		if err != nil || cfg.StallNotice != want {
			t.Fatalf("%s: stall_notice=%v err=%v", doc, cfg.StallNotice, err)
		}
	}
	if !liveKeys["stall_notice"] {
		t.Fatal("stall_notice must apply without a restart")
	}
}

// Configurations saved while the notice was on by default hold true: turned off once, so a
// later choice stays.
func TestSavedStallNoticeTurnedOffOnce(t *testing.T) {
	e := newStoreEnv(t)
	save := func(doc string) {
		t.Helper()
		if _, _, err := e.s.Save([]byte(doc), "control-panel", "", ""); err != nil {
			t.Fatal(err)
		}
	}
	start := func() Config {
		t.Helper()
		if err := e.s.Bootstrap(nil); err != nil {
			t.Fatal(err)
		}
		return e.current(t)
	}
	save(`{"stall_notice": true, "metrics_port": 9091, "telemetry_id": "x"}`)
	if c := start(); c.StallNotice || c.MetricsPort != 9091 || c.TelemetryID != "x" {
		t.Fatalf("first start: notice=%v port=%d id=%q", c.StallNotice, c.MetricsPort, c.TelemetryID)
	}
	n := len(e.versions(t))
	start()
	if len(e.versions(t)) != n {
		t.Fatal("a second start must save nothing")
	}
	save(`{"stall_notice": true, "telemetry_id": "x"}`)
	if c := start(); !c.StallNotice {
		t.Fatal("a value chosen after the change must stay")
	}
}

func TestImportedStallNoticeTurnedOff(t *testing.T) {
	e := newStoreEnv(t)
	os.WriteFile(e.file, []byte(`{"stall_notice": true, "metrics_port": 9091}`), 0644)
	if err := e.s.Bootstrap([]string{e.file}); err != nil {
		t.Fatal(err)
	}
	if c := e.current(t); c.StallNotice || c.MetricsPort != 9091 {
		t.Fatalf("notice=%v port=%d", c.StallNotice, c.MetricsPort)
	}
}

// The version that turns it off keeps the origin of the one it replaces: a stray config.json
// must not replace a configuration saved by the user, and must still replace plain defaults.
func TestStallNoticeOffKeepsTheOrigin(t *testing.T) {
	for source, port := range map[string]int{"cli": 9091, "default": 9092} {
		e := newStoreEnv(t)
		if _, _, err := e.s.Save([]byte(`{"stall_notice": true, "metrics_port": 9091, "telemetry_id": "x"}`), source, "", ""); err != nil {
			t.Fatal(err)
		}
		if err := e.s.Bootstrap(nil); err != nil {
			t.Fatal(err)
		}
		os.WriteFile(e.file, []byte(`{"metrics_port": 9092}`), 0644)
		if err := e.s.Bootstrap([]string{e.file}); err != nil {
			t.Fatal(err)
		}
		if c := e.current(t); c.MetricsPort != port || c.StallNotice {
			t.Errorf("%s: port=%d notice=%v, want port %d", source, c.MetricsPort, c.StallNotice, port)
		}
	}
}
