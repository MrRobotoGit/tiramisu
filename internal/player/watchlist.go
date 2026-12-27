package player

import (
	"errors"
	"log"
	"net/http"
	"regexp"

	"tiramisu/internal/library"
	"tiramisu/internal/wanted"
)

// Requests takes in charge the titles the app asks for (*wanted.Service).
type Requests interface {
	Request(t wanted.Title) error
	Stop()
	Wait()
}

type watchlistRequest struct {
	Type   string `json:"type"`
	TMDBID int    `json:"tmdb_id"`
	IMDBID string `json:"imdb_id"`
	Title  string `json:"title"`
	Year   int    `json:"year"`
}

var reIMDBID = regexp.MustCompile(`^tt\d{7,10}$`)

// watchlistAdd answers before any work is done: the app only ever learns that it was asked.
func (h *handler) watchlistAdd(w http.ResponseWriter, r *http.Request) {
	var in watchlistRequest
	if !decodeBody(w, r, &in) {
		return
	}
	switch {
	case in.Type != "movie" && in.Type != "tv":
		writeError(w, http.StatusBadRequest, "type must be movie or tv")
		return
	case in.TMDBID < 0:
		writeError(w, http.StatusBadRequest, "tmdb_id must be positive")
		return
	case in.IMDBID != "" && !reIMDBID.MatchString(in.IMDBID):
		writeError(w, http.StatusBadRequest, "imdb_id must be ttNNNNNNN")
		return
	case in.TMDBID == 0 && in.IMDBID == "":
		writeError(w, http.StatusBadRequest, "tmdb_id or imdb_id is required")
		return
	}
	if h.d.Requests == nil {
		writeError(w, http.StatusServiceUnavailable, wanted.ErrUnavailable.Error())
		return
	}
	err := h.d.Requests.Request(wanted.Title{Type: in.Type, TMDBID: in.TMDBID, IMDB: in.IMDBID, Name: in.Title, Year: in.Year})
	switch {
	case err == nil:
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "accepted"})
	case errors.Is(err, library.ErrLibraryFromMaster):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, wanted.ErrUnavailable):
		writeError(w, http.StatusServiceUnavailable, err.Error())
	default:
		log.Printf("[Player] watchlist %s: %v", in.Type, err)
		writeError(w, http.StatusServiceUnavailable, wanted.ErrUnavailable.Error())
	}
}
