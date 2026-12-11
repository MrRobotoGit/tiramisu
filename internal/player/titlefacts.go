package player

import (
	"net/http"

	"tiramisu/internal/libraryview"
)

// TitleFacts is what the engine knows of one film file, as the Library drawer shows it.
type TitleFacts struct {
	Ready       string   `json:"ready"` // "instant", "cold" or "dead"
	Release     string   `json:"release,omitempty"`
	Tags        []string `json:"tags"`
	Audio       []string `json:"audio"`
	Size        int64    `json:"size"`
	DurationSec int64    `json:"duration_sec,omitempty"`
	BitrateKbps int64    `json:"bitrate_kbps,omitempty"`
	HeadBytes   int64    `json:"head_bytes"`
	TailReady   bool     `json:"tail_ready"`
	AddedNS     int64    `json:"added_ns"`
	LastUsed    int64    `json:"last_used,omitempty"`
	Failures    int      `json:"failures,omitempty"`
	FirstFail   int64    `json:"first_fail,omitempty"`
}

func factsOf(d *libraryview.Detail) TitleFacts {
	return TitleFacts{Ready: d.Ready, Release: d.Release, Tags: d.Tags, Audio: d.Audio, Size: d.Size,
		DurationSec: d.DurationSec, BitrateKbps: d.BitrateKbps, HeadBytes: d.HeadBytes, TailReady: d.TailReady,
		AddedNS: d.AddedNS, LastUsed: d.LastUsed, Failures: d.Failures, FirstFail: d.FirstFail}
}

func (h *handler) titleFacts(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	if path == "" {
		writeError(w, http.StatusBadRequest, "path is required")
		return
	}
	if h.d.Title == nil {
		writeError(w, http.StatusNotFound, "no library view")
		return
	}
	d, ok, err := h.d.Title(path)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !ok {
		writeError(w, http.StatusNotFound, "no film at that path")
		return
	}
	writeJSON(w, http.StatusOK, factsOf(d))
}
