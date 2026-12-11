package config

import "testing"

func TestBonjourOnByDefault(t *testing.T) {
	for doc, want := range map[string]bool{`{}`: true, `{"bonjour_enabled": false}`: false, `{"bonjour_enabled": true}`: true} {
		cfg, err := applyDocument([]byte(doc))
		if err != nil || cfg.BonjourEnabled != want {
			t.Fatalf("%s: bonjour_enabled=%v err=%v", doc, cfg.BonjourEnabled, err)
		}
	}
}
