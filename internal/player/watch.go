package player

import (
	"encoding/json"
	"errors"
	"net/http"
	"regexp"

	"tiramisu/internal/metadb"
)

// WatchState is where the player left a title. Updated is Unix seconds.
type WatchState struct {
	Key       string  `json:"key"`
	Position  float64 `json:"position"`
	Duration  float64 `json:"duration"`
	Watched   bool    `json:"watched"`
	UpdatedAt int64   `json:"updated"`
}

// WatchStore keeps watch states; rows are never deleted.
type WatchStore interface {
	Put(WatchState) error
	// PutProgress stores a position without touching the watched flag.
	PutProgress(key string, pos, dur float64, at int64) error
	List() ([]WatchState, error)
}

var watchKeyRe = regexp.MustCompile(`^tt\d{7,10}(:S\d{2}E\d{2,3})?$`)

func validWatchKey(k string) bool { return watchKeyRe.MatchString(k) }

// beyondEnd reports a position more than 1 s past a known duration.
func beyondEnd(pos, dur float64) bool { return dur > 0 && pos > dur+1 }

// decodeBody decodes a small JSON body, answering 413 or 400 itself when it fails.
func decodeBody(w http.ResponseWriter, r *http.Request, v any) bool {
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(v)
	var tooBig *http.MaxBytesError
	switch {
	case errors.As(err, &tooBig):
		writeError(w, http.StatusRequestEntityTooLarge, "body over 4 KiB")
	case err != nil:
		writeError(w, http.StatusBadRequest, "malformed body")
	}
	return err == nil
}

func (h *handler) watchList(w http.ResponseWriter, r *http.Request) {
	if h.d.Watch == nil {
		writeError(w, http.StatusServiceUnavailable, "watch state unavailable")
		return
	}
	items, err := h.d.Watch.List()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "watch state unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string][]WatchState{"items": items})
}

func (h *handler) watchPut(w http.ResponseWriter, r *http.Request) {
	var st WatchState
	if !decodeBody(w, r, &st) {
		return
	}
	if !validWatchKey(st.Key) {
		writeError(w, http.StatusBadRequest, "key must be ttNNNNNNN or ttNNNNNNN:SxxEyy")
		return
	}
	if st.Position < 0 || st.Duration < 0 || st.UpdatedAt < 0 {
		writeError(w, http.StatusBadRequest, "position, duration and updated must not be negative")
		return
	}
	if beyondEnd(st.Position, st.Duration) {
		writeError(w, http.StatusBadRequest, "position past duration")
		return
	}
	if h.d.Watch == nil {
		writeError(w, http.StatusServiceUnavailable, "watch state unavailable")
		return
	}
	if st.UpdatedAt == 0 {
		st.UpdatedAt = h.now().Unix()
	}
	if err := h.d.Watch.Put(st); err != nil {
		writeError(w, http.StatusServiceUnavailable, "watch state unavailable")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// NewWatchStore keeps watch states in the state DB.
func NewWatchStore(db *metadb.DB) WatchStore { return dbWatch{db} }

type dbWatch struct{ db *metadb.DB }

func (s dbWatch) Put(w WatchState) error { return s.db.PutWatchState(metadb.WatchState(w)) }

func (s dbWatch) PutProgress(key string, pos, dur float64, at int64) error {
	return s.db.PutWatchProgress(key, pos, dur, at)
}

func (s dbWatch) List() ([]WatchState, error) {
	rows, err := s.db.ListWatchStates()
	if err != nil {
		return nil, err
	}
	out := make([]WatchState, len(rows))
	for i, r := range rows {
		out[i] = WatchState(r)
	}
	return out, nil
}
