package config

import (
	"encoding/json"
	"testing"
)

func TestMovieReleaseTitleCheckConfiguration(t *testing.T) {
	for _, mode := range []string{"report", "enforce", "off", "", "unexpected"} {
		t.Run(mode, func(t *testing.T) {
			c, err := Resolve([]byte(`{}`), Env{})
			if err != nil {
				t.Fatal(err)
			}
			if c.MovieReleaseTitleCheck != "enforce" {
				t.Fatal("default must be enforce")
			}
			before, err := Document(c)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := json.Marshal(map[string]string{"movie_release_title_check": mode})
			c, err = c.Patch(body)
			if err != nil {
				t.Fatal(err)
			}
			doc, err := Document(c)
			if err != nil {
				t.Fatal(err)
			}
			if mode != "enforce" && !NeedsRestart(Diff(before, doc)) {
				t.Fatal("policy change must require restart")
			}
			loaded, err := Resolve(doc, Env{})
			if err != nil {
				t.Fatal(err)
			}
			loaded, err = loaded.Patch([]byte(`{"telemetry":false}`))
			if err != nil {
				t.Fatal(err)
			}
			if loaded.MovieReleaseTitleCheck != mode {
				t.Fatalf("mode changed on save/load or unrelated patch: %q", loaded.MovieReleaseTitleCheck)
			}
		})
	}
}
