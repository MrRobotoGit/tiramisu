package player

import (
	"errors"
	"fmt"
	"log"
	"net/http"
)

// Playback drives the engine for a title the player is streaming, by its stub path.
type Playback interface {
	// Start marks the title playing and raises its priority; repeated calls are no-ops.
	Start(stubPath string) error
	// Stop reports whether the stall notice replaced part of the film in this playback.
	Stop(stubPath string) (noticed bool, err error)
}

// ErrNotOpen is returned by Playback when the title has no playback state yet.
var ErrNotOpen = errors.New("not open")

type playerEvent struct {
	Session  string   `json:"session"`
	Path     string   `json:"path"`
	Event    string   `json:"event"`
	Position *float64 `json:"position"` // optional: without both, stored progress is left alone
	Duration *float64 `json:"duration"`
}

func (h *handler) events(w http.ResponseWriter, r *http.Request) {
	var ev playerEvent
	if !decodeBody(w, r, &ev) {
		return
	}
	hasTimes := ev.Position != nil && ev.Duration != nil
	switch {
	case ev.Session == "" || len(ev.Session) > maxSession:
		writeError(w, http.StatusBadRequest, "session missing or too long")
		return
	case ev.Path == "":
		writeError(w, http.StatusBadRequest, "path missing")
		return
	case ev.Event != "start" && ev.Event != "progress" && ev.Event != "pause" && ev.Event != "stop":
		writeError(w, http.StatusBadRequest, "event must be start, progress, pause or stop")
		return
	case ev.Position != nil && *ev.Position < 0 || ev.Duration != nil && *ev.Duration < 0:
		writeError(w, http.StatusBadRequest, "position and duration must not be negative")
		return
	case hasTimes && beyondEnd(*ev.Position, *ev.Duration):
		writeError(w, http.StatusBadRequest, "position past duration")
		return
	}
	if h.d.Library == nil || h.d.Playback == nil {
		writeError(w, http.StatusServiceUnavailable, "playback unavailable")
		return
	}
	t, ok := h.d.Library.Lookup(ev.Path)
	stub, sok := h.d.Library.StubPath(ev.Path)
	if !ok || !sok {
		writeError(w, http.StatusNotFound, "not a library title")
		return
	}
	var noticed bool
	var err error
	switch ev.Event {
	case "start", "progress":
		err = h.d.Playback.Start(stub)
	case "stop":
		noticed, err = h.d.Playback.Stop(stub)
	}
	if ev.Event == "stop" {
		h.d.Readers.end(ev.Session)
	} else if err == nil {
		h.noteReader(r, ev.Session, t.Path)
	}
	if errors.Is(err, ErrNotOpen) {
		writeError(w, http.StatusConflict, "not open")
		return
	}
	if err != nil {
		log.Printf("[Player] %s %s: %v", ev.Event, ev.Path, err)
		writeError(w, http.StatusInternalServerError, "playback change failed")
		return
	}
	if key := watchKey(t); key != "" && hasTimes && h.d.Watch != nil {
		if err := h.d.Watch.PutProgress(key, *ev.Position, *ev.Duration, h.now().Unix()); err != nil {
			log.Printf("[Player] watch state %s: %v", key, err)
		}
	}
	if noticed {
		w.Header().Set("X-Stall-Notice", "1") // the bytes the app cached are not all the film's
	}
	w.WriteHeader(http.StatusNoContent)
}

// watchKey names a title across releases: the film's IMDb id, or the show's plus the episode.
func watchKey(t Title) string {
	var key string
	switch t.Kind {
	case "movie":
		key = t.IMDB
	case "episode":
		if t.ShowIMDB != "" {
			key = fmt.Sprintf("%s:S%02dE%02d", t.ShowIMDB, t.Season, t.Episode)
		}
	}
	if !validWatchKey(key) {
		return ""
	}
	return key
}
