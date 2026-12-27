// Package player is the HTTP API of the Tiramisu player apps under /api/player/v1.
package player

import (
	"encoding/json"
	"net/http"
	"time"

	"tiramisu/internal/libraryview"
)

// TokenMaker mints the token a paired player keeps.
type TokenMaker interface {
	CreatePlayerToken(name string) (id int64, token string, err error)
}

// Deps is what the player API needs from the engine.
type Deps struct {
	Auth TokenMaker
	// Session reports a Control Panel session (or sign-in off); bearer tokens never count.
	Session func(r *http.Request) bool
	// ClientIP names the device behind a trusted proxy; nil uses RemoteAddr.
	ClientIP func(r *http.Request) string
	TMDBKey  func() string
	// MDBListKey is handed to the app for ratings; "" when unset.
	MDBListKey func() string
	// CAFingerprint is the SHA-256 of the local CA, colon hex; "" without HTTPS or with an own certificate.
	CAFingerprint func() string
	// RequirePlayer guards the player-token routes; without it they are not mounted.
	RequirePlayer func(http.Handler) http.Handler
	Library       Catalog
	// Mount is the FUSE mount point the library paths are relative to.
	Mount    func() string
	Playback Playback
	Watch    WatchStore
	// Device names the paired device behind a request RequirePlayer let through.
	Device      func(r *http.Request) (id int64, name string, ok bool)
	MediaServer *MediaServers // nil: no media server source
	// Readers records which paired device plays what; nil records nothing.
	Readers *Readers
	// Title is the Library drawer of a film, by FUSE path; nil answers 404.
	Title func(path string) (*libraryview.Detail, bool, error)
	// Requests takes the titles the app asks for; nil answers 503.
	Requests Requests
}

type handler struct {
	d        Deps
	now      func() time.Time
	pairs    *pairings
	startLim *limiter
	files    *handles
	changes  *changeLog
}

func newHandler(d Deps, now func() time.Time) *handler {
	return &handler{d: d, now: now, pairs: newPairings(now), startLim: newLimiter(now, 5, time.Minute), files: newHandles(now), changes: newChangeLog()}
}

// Register mounts the player API on mux and returns its readers, for the dashboard.
func Register(mux *http.ServeMux, d Deps) *Readers {
	h := newHandler(d, time.Now)
	h.routes(mux)
	go h.files.reap()
	live.mu.Lock()
	live.all = append(live.all, h.files)
	if d.Requests != nil {
		live.requests = append(live.requests, d.Requests)
	}
	live.mu.Unlock()
	return d.Readers
}

func (h *handler) routes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/player/v1/pair", h.pairStart)
	mux.HandleFunc("GET /api/player/v1/pair/{id}", h.pairPoll)
	mux.HandleFunc("GET /api/player/v1/pairings", h.pairingsList)
	mux.HandleFunc("POST /api/player/v1/pairings/{id}/approve", h.pairingApprove)
	mux.HandleFunc("POST /api/player/v1/pairings/{id}/deny", h.pairingDeny)
	if h.d.RequirePlayer == nil {
		return
	}
	mux.Handle("GET /api/player/v1/file", h.d.RequirePlayer(http.HandlerFunc(h.file)))
	mux.Handle("GET /api/player/v1/titles", h.d.RequirePlayer(http.HandlerFunc(h.titles)))
	mux.Handle("GET /api/player/v1/titles/changes", h.d.RequirePlayer(http.HandlerFunc(h.titleChanges)))
	mux.Handle("POST /api/player/v1/events", h.d.RequirePlayer(http.HandlerFunc(h.events)))
	mux.Handle("GET /api/player/v1/watch", h.d.RequirePlayer(http.HandlerFunc(h.watchList)))
	mux.Handle("PUT /api/player/v1/watch", h.d.RequirePlayer(http.HandlerFunc(h.watchPut)))
	mux.Handle("GET /api/player/v1/mediaserver", h.d.RequirePlayer(http.HandlerFunc(h.mediaServer)))
	mux.Handle("GET /api/player/v1/keys", h.d.RequirePlayer(http.HandlerFunc(h.keys)))
	mux.Handle("GET /api/player/v1/title", h.d.RequirePlayer(http.HandlerFunc(h.titleFacts)))
	mux.Handle("POST /api/player/v1/watchlist", h.d.RequirePlayer(http.HandlerFunc(h.watchlistAdd)))
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func call(f func() string) string {
	if f == nil {
		return ""
	}
	return f()
}
