package config

import (
	"testing"
)

func TestMovieRequireHomeReleaseConfiguration(t *testing.T) {
	c, err := Resolve([]byte(`{}`), Env{})
	if err != nil {
		t.Fatal(err)
	}
	if !c.MovieRequireHomeRelease {
		t.Fatal("availability requirement must default to on")
	}
	for _, enabled := range []bool{false, true} {
		before, err := Document(c)
		if err != nil {
			t.Fatal(err)
		}
		patch := []byte(`{"movie_require_home_release":false}`)
		if enabled {
			patch = []byte(`{"movie_require_home_release":true}`)
		}
		c, err = c.Patch(patch)
		if err != nil {
			t.Fatal(err)
		}
		doc, err := Document(c)
		if err != nil {
			t.Fatal(err)
		}
		if !NeedsRestart(Diff(before, doc)) {
			t.Fatal("availability change must require restart")
		}
		c, err = Resolve(doc, Env{})
		if err != nil {
			t.Fatal(err)
		}
		c, err = c.Patch([]byte(`{"telemetry":false}`))
		if err != nil {
			t.Fatal(err)
		}
		if c.MovieRequireHomeRelease != enabled {
			t.Fatal("availability setting lost on save/load or unrelated patch")
		}
	}
}
