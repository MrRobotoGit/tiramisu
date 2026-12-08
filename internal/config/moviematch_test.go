package config

import (
	"encoding/json"
	"testing"
)

func TestMovieFilenameCheckConfiguration(t *testing.T) {
	for _, mode := range []string{"off", "report", "enforce", "unexpected"} {
		c, err := Resolve([]byte(`{}`), Env{})
		if err != nil {
			t.Fatal(err)
		}
		if c.MovieFilenameCheck != "enforce" {
			t.Fatal("default must be enforce")
		}
		body, _ := json.Marshal(map[string]string{"movie_filename_check": mode})
		next, err := c.Patch(body)
		if err != nil {
			t.Fatal(err)
		}
		doc, err := Document(next)
		if err != nil {
			t.Fatal(err)
		}
		loaded, err := Resolve(doc, Env{})
		if err != nil {
			t.Fatal(err)
		}
		if mode != "enforce" && !NeedsRestart(Diff([]byte(`{}`), doc)) {
			t.Fatal("policy change must require restart")
		}
		if loaded.MovieFilenameCheck != mode {
			t.Fatalf("mode lost on save/load: %q", loaded.MovieFilenameCheck)
		}
		patched, err := loaded.Patch([]byte(`{"telemetry":false}`))
		if err != nil {
			t.Fatal(err)
		}
		if patched.MovieFilenameCheck != mode {
			t.Fatal("unrelated patch changed policy")
		}
	}
}
