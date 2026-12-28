package libraryview

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"tiramisu/internal/catalog/tmdb"
	"tiramisu/internal/webui"
)

var (
	reTMDBImage = regexp.MustCompile(`^/[A-Za-z0-9]{8,40}\.(jpg|png)$`)
	reMBID      = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	reDeezerID  = regexp.MustCompile(`^[1-9][0-9]{0,11}$`)
)

//go:embed page.html
var pageSrc string

var pageHTML = []byte(webui.WithRail(pageSrc, "library"))

// Register mounts the page at GET /library and its UI-only JSON under /api/library-view/.
func Register(mux *http.ServeMux, d Deps) *View {
	v := New(d)
	var p *posters
	if d.PosterDir != "" {
		p = newPosters(d.PosterDir, d.TMDBKey, v.d.Logf)
		v.tmdb = p.tmdbClient
		mux.HandleFunc("GET /api/library-view/poster", func(w http.ResponseWriter, r *http.Request) {
			imdb := r.URL.Query().Get("imdb")
			if !reIMDB.MatchString(imdb) {
				http.Error(w, "imdb is tt followed by 7 to 10 digits", http.StatusBadRequest)
				return
			}
			p.serveImage(w, r, imdb, p.movieFetch(imdb))
		})
		// Only titles the library holds: the cache must not grow with whatever a client asks.
		mux.HandleFunc("GET /api/library-view/art", func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			if key := q.Get("show"); key != "" {
				name, year, ok := v.hasShow(key)
				if !ok {
					http.Error(w, "no such show", http.StatusNotFound)
					return
				}
				p.serveImage(w, r, showStem(key), p.showFetch(name, year))
				return
			}
			artist, album := q.Get("artist"), q.Get("album")
			if !v.hasAlbum(artist, album) {
				http.Error(w, "no such album", http.StatusNotFound)
				return
			}
			p.serveImage(w, r, albumStem(artist, album), p.albumFetch(artist, album))
		})
	}
	if p != nil {
		// TMDB posters of titles not in the library yet, for the search: the page's CSP allows
		// only this origin. Cached like the library's own, under the poster path's name.
		mux.HandleFunc("GET /api/library-view/tmdb-image", func(w http.ResponseWriter, r *http.Request) {
			path := r.URL.Query().Get("path")
			if !reTMDBImage.MatchString(path) {
				http.Error(w, "path is a TMDB poster path such as /abc123.jpg", http.StatusBadRequest)
				return
			}
			p.pruneSearch()
			p.serveImage(w, r, "tmdb-"+strings.TrimSuffix(strings.TrimPrefix(path, "/"), filepath.Ext(path)), p.pathFetch(path))
		})
	}
	if p != nil {
		// The seasons of a show to add, for the search's season picker.
		mux.HandleFunc("GET /api/library-view/tmdb-show", func(w http.ResponseWriter, r *http.Request) {
			id, err := strconv.Atoi(r.URL.Query().Get("id"))
			if err != nil || id <= 0 {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "id is a TMDB show id"})
				return
			}
			c, err := p.tmdbClient()
			if err != nil {
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
				return
			}
			d, err := c.TVDetails(r.Context(), id)
			if err != nil {
				writeJSON(w, http.StatusBadGateway, map[string]string{"error": "TMDB: " + redact(err)})
				return
			}
			// Only seasons that started airing: an announced one has no release to find.
			today := v.d.Now().Format("2006-01-02")
			seasons := []int{}
			for _, se := range d.Seasons {
				if se.SeasonNumber > 0 && se.EpisodeCount > 0 && se.AirDate != "" && se.AirDate <= today {
					seasons = append(seasons, se.SeasonNumber)
				}
			}
			writeJSON(w, http.StatusOK, map[string]any{"seasons": seasons})
		})
	}
	if p != nil {
		// The credits of a title to add, the way the library's drawers print them.
		mux.HandleFunc("GET /api/library-view/tmdb-credits", func(w http.ResponseWriter, r *http.Request) {
			kind := r.URL.Query().Get("kind")
			id, err := strconv.Atoi(r.URL.Query().Get("id"))
			if (kind != "movie" && kind != "tv") || err != nil || id <= 0 {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "kind is movie or tv, id a TMDB id"})
				return
			}
			p.pruneSearch()
			people, cast, _ := p.credits(r.Context(), fmt.Sprintf("tmdb-cr-%s-%d", kind, id), p.tmdbCreditsFetch(kind, id))
			if people == nil {
				people = []tmdb.Credit{}
			}
			if cast == nil {
				cast = []tmdb.Credit{}
			}
			writeJSON(w, http.StatusOK, map[string]any{"people": people, "cast": cast})
		})
		// An artist's picture from Deezer, for an artist the library holds.
		mux.HandleFunc("GET /api/library-view/artist-image", func(w http.ResponseWriter, r *http.Request) {
			name := strings.TrimSpace(r.URL.Query().Get("name"))
			if name == "" || len(name) > 200 || !v.hasArtist(name) {
				http.Error(w, "no such artist", http.StatusNotFound)
				return
			}
			p.serveImage(w, r, "artist-"+digest(foldName(name)), p.artistImageFetch(name))
		})
		// The cover of an album to add, by its MusicBrainz release group (Cover Art Archive) or
		// its Deezer id (a Deezer search result), cached and pruned like the TMDB search posters.
		mux.HandleFunc("GET /api/library-view/cover", func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			rg, dz := q.Get("rg"), q.Get("deezer")
			switch {
			case reMBID.MatchString(rg):
				p.pruneSearch()
				artist, album := q.Get("artist"), q.Get("album")
				stem := "tmdb-rg-" + rg
				if artist != "" || album != "" {
					// The names choose a Deezer fallback: they are part of the key, so a request
					// cannot file another album's cover under this release group.
					stem += "-" + digest(strings.ToLower(artist)+"\x00"+strings.ToLower(album))
				}
				p.serveImage(w, r, stem, p.coverFetch(rg, artist, album))
			case reDeezerID.MatchString(dz):
				p.pruneSearch()
				p.serveImage(w, r, "tmdb-dz-"+dz, p.deezerCoverFetch(dz))
			default:
				http.Error(w, "rg is a MusicBrainz release group id, deezer a Deezer album id", http.StatusBadRequest)
			}
		})
	}
	pg := &pages{store: d.Cache}
	// A person's page: TMDB details and credits, matched against the library.
	mux.HandleFunc("GET /api/library-view/person", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.Atoi(r.URL.Query().Get("id"))
		if err != nil || id <= 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "id is a TMDB person id"})
			return
		}
		if p == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "TMDB is not configured"})
			return
		}
		page, err := v.Person(r.Context(), p, pg, id)
		switch {
		case errors.Is(err, errNoKey):
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "no TMDB key configured"})
		case err != nil:
			v.d.Logf("[Library] person %d: %s", id, redact(err))
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": "TMDB did not answer; try again in a moment"})
		default:
			writeJSON(w, http.StatusOK, page)
		}
	})
	// A held title's TMDB recommendations: ?imdb= for a film, ?show= (folder key) for a series.
	mux.HandleFunc("GET /api/library-view/more", func(w http.ResponseWriter, r *http.Request) {
		if p == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "TMDB is not configured"})
			return
		}
		q := r.URL.Query()
		page, err := v.More(r.Context(), p, pg, q.Get("imdb"), q.Get("show"))
		switch {
		case errors.Is(err, errUnknownTitle):
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such title"})
		case errors.Is(err, errNoKey):
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "no TMDB key configured"})
		case err != nil:
			v.d.Logf("[Library] more like %s%s: %s", q.Get("imdb"), q.Get("show"), redact(err))
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": "TMDB did not answer; try again in a moment"})
		default:
			writeJSON(w, http.StatusOK, page)
		}
	})
	// An artist's page: the albums held and the related artists held too.
	mux.HandleFunc("GET /api/library-view/artist", func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimSpace(r.URL.Query().Get("name"))
		if name == "" || len(name) > 200 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "name is the artist's name"})
			return
		}
		page, err := v.Artist(r.Context(), pg, name)
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "the library cannot be read right now"})
			return
		}
		writeJSON(w, http.StatusOK, page)
	})
	// An artist's bio: the opening of their Wikipedia article, found through their Deezer id.
	mux.HandleFunc("GET /api/library-view/artist-bio", func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimSpace(r.URL.Query().Get("name"))
		if name == "" || len(name) > 200 || !v.hasArtist(name) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such artist in the library"})
			return
		}
		bio, ok, err := pg.artistBio(r.Context(), name)
		switch {
		case err != nil:
			if !errors.Is(err, context.Canceled) {
				v.d.Logf("[Library] bio of %s: %v", name, err)
			}
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": "the bio could not be read; try again in a moment"})
		case !ok:
			writeJSON(w, http.StatusOK, ArtistBio{})
		default:
			writeJSON(w, http.StatusOK, bio)
		}
	})
	// Which titles of a search the library already holds (the page hides them).
	mux.HandleFunc("POST /api/library-view/present", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			IMDB  []string  `json:"imdb"`
			Shows []ShowRef `json:"shows"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil || len(body.IMDB)+len(body.Shows) > 100 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "the body is {imdb: [...], shows: [{name, year}]}, at most 100 titles"})
			return
		}
		pr, err := v.Present(body.IMDB, body.Shows)
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "the library cannot be read right now"})
			return
		}
		writeJSON(w, http.StatusOK, pr)
	})
	mux.HandleFunc("GET /library", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Write(pageHTML)
	})
	mux.HandleFunc("GET /api/library-view/overview", func(w http.ResponseWriter, r *http.Request) {
		get := v.Overview
		if r.URL.Query().Get("fresh") == "1" {
			get = v.Fresh
		}
		ov, err := get()
		if err != nil {
			v.d.Logf("[Library] WARNING: overview: %v", err)
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "the library cannot be read right now"})
			return
		}
		writeJSON(w, http.StatusOK, ov)
	})
	mux.HandleFunc("GET /api/library-view/title", func(w http.ResponseWriter, r *http.Request) {
		d, ok, err := v.Title(r.URL.Query().Get("path"))
		switch {
		case err != nil:
			v.d.Logf("[Library] WARNING: title: %v", err)
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "the library cannot be read right now"})
		case !ok:
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such film"})
		default:
			if p != nil {
				d.People, d.Cast, d.Plot = p.movieCredits(r.Context(), d.IMDB)
				d.Director = names(d.People)
			}
			writeJSON(w, http.StatusOK, d)
		}
	})
	mux.HandleFunc("GET /api/library-view/list", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		offset, _ := strconv.Atoi(q.Get("offset"))
		limit, _ := strconv.Atoi(q.Get("limit"))
		p, ok, err := v.List(q.Get("kind"), q.Get("sort"), q.Get("q"), offset, limit)
		switch {
		case err != nil:
			v.d.Logf("[Library] WARNING: list: %v", err)
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "the library cannot be read right now"})
		case !ok:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "kind is films, shows or albums"})
		default:
			writeJSON(w, http.StatusOK, p)
		}
	})
	mux.HandleFunc("GET /api/library-view/album", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		d, ok, err := v.AlbumDetail(q.Get("artist"), q.Get("album"))
		switch {
		case err != nil:
			v.d.Logf("[Library] WARNING: album: %v", err)
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "the library cannot be read right now"})
		case !ok:
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such album"})
		default:
			writeJSON(w, http.StatusOK, d)
		}
	})
	mux.HandleFunc("GET /api/library-view/series", func(w http.ResponseWriter, r *http.Request) {
		key := r.URL.Query().Get("key")
		d, ok, err := v.SeriesAired(r.Context(), key)
		switch {
		case err != nil:
			v.d.Logf("[Library] WARNING: series: %v", err)
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "the library cannot be read right now"})
		case !ok:
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such show"})
		default:
			if p != nil {
				d.People, d.Cast, d.Plot = p.credits(r.Context(), showStem(key), p.showFetch(d.Name, d.Year))
				d.Creator = names(d.People)
			}
			writeJSON(w, http.StatusOK, d)
		}
	})
	// Public (documented in /api-docs): the same actions MCP offers as tools.
	mux.HandleFunc("POST /api/library/series/{action}", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Key string `json:"key"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil || body.Key == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "the body is {\"key\": \"<show folder>\"}"})
			return
		}
		var act *SeriesAction
		var err error
		switch r.PathValue("action") {
		case "find":
			act, err = v.FindMissing(body.Key)
		case "replace":
			act, err = v.ReplaceRelease(r.Context(), body.Key)
		case "remove":
			act, err = v.RemoveSeries(r.Context(), body.Key)
		default:
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "the action is find, replace or remove"})
			return
		}
		switch {
		case errors.Is(err, ErrUnknownShow):
			writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error(), "result": act})
		case err != nil:
			v.d.Logf("[Library] %s %s: %v", r.PathValue("action"), body.Key, err)
			writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error(), "result": act})
		default:
			v.d.Logf("[Library] %s %s: %+v", r.PathValue("action"), body.Key, *act)
			writeJSON(w, http.StatusOK, act)
		}
	})
	return v
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}
