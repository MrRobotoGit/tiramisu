package player

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Title is a library entry the player can stream. Fields are a contract: only ever added.
type Title struct {
	Path     string `json:"path"` // library FUSE path, slash-separated, e.g. "movies/Dune (2021)/Dune.mkv"
	Kind     string `json:"kind"` // "movie" or "episode"
	IMDB     string `json:"imdb,omitempty"`
	Show     string `json:"show,omitempty"`
	ShowIMDB string `json:"show_imdb,omitempty"`
	Season   int    `json:"season,omitempty"`
	Episode  int    `json:"episode,omitempty"`
	Year     int    `json:"year,omitempty"`
	Size     int64  `json:"size"`
	AddedNS  int64  `json:"added_ns"`
	Ready    bool   `json:"ready"` // false when the reaper found no peers for the release
}

// Catalog is the library as the player sees it; only titles it knows can be read.
type Catalog interface {
	// Titles is the whole library, movies and episodes; nil when it cannot be read
	// (never pass that off as an empty library: the app would drop every title).
	Titles() []Title
	Lookup(fusePath string) (Title, bool)
	// StubPath is the title's stub on disk (library.Item.Path), the playback registry key.
	StubPath(fusePath string) (string, bool)
}

func (h *handler) titles(w http.ResponseWriter, r *http.Request) {
	var since int64
	if s := r.URL.Query().Get("since"); s != "" {
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil || n < 0 {
			writeError(w, http.StatusBadRequest, "since must be a non-negative integer")
			return
		}
		since = n
	}
	var all []Title
	var built time.Time
	if h.d.Library != nil {
		all, built = titlesAt(h.d.Library, false)
	}
	if all == nil {
		writeError(w, http.StatusServiceUnavailable, "library unavailable")
		return
	}
	all, cursor := h.changes.observe(all, built)
	if since > 0 {
		cursor = "" // a partial list: its cursor would cover removals the client never saw
	}
	full, err := json.Marshal(all)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "cannot encode titles")
		return
	}
	sum := sha256.Sum256(full)
	etag := hex.EncodeToString(sum[:16])
	w.Header().Set("ETag", `"`+etag+`"`)
	if cursor != "" {
		w.Header().Set("X-Titles-Cursor", cursor) // also on a 304: the list may be the same after a restart
	}
	w.Header().Set("Cache-Control", "no-cache")
	if etagMatch(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	body := json.RawMessage(full)
	if since > 0 {
		out := []Title{}
		for _, t := range all {
			if t.AddedNS > since {
				out = append(out, t)
			}
		}
		if body, err = json.Marshal(out); err != nil {
			writeError(w, http.StatusInternalServerError, "cannot encode titles")
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(struct {
		Titles json.RawMessage `json:"titles"`
		ETag   string          `json:"etag"`
		Cursor string          `json:"cursor,omitempty"`
	}{body, etag, cursor})
}

func etagMatch(header, etag string) bool {
	for _, v := range strings.Split(header, ",") {
		v = strings.TrimPrefix(strings.TrimSpace(v), "W/")
		if v == "*" || v == `"`+etag+`"` {
			return true
		}
	}
	return false
}
