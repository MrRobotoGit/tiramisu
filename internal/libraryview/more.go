package libraryview

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"tiramisu/internal/catalog/tmdb"
)

// MorePage is a title's "More like this": TMDB's recommendations, the held ones apart.
type MorePage struct {
	InLibrary []HeldTitle `json:"in_library"`
	ToAdd     []CreditRow `json:"to_add"`
}

var errUnknownTitle = errors.New("no such title in the library")

// More builds the recommendations of a held film (by IMDb id) or show (by folder key),
// asked of TMDB once a day.
func (v *View) More(ctx context.Context, p *posters, pg *pages, imdb, showKey string) (*MorePage, error) {
	var key, kind, name, year string
	switch {
	case reIMDB.MatchString(imdb):
		key, kind = "tmdb-more:movie:"+imdb, "movie"
	case showKey != "":
		n, y, ok := v.hasShow(showKey)
		if !ok {
			return nil, errUnknownTitle
		}
		key, kind, name, year = "tmdb-more:tv:"+foldName(n)+":"+y, "tv", n, y
	default:
		return nil, errUnknownTitle
	}
	recs, ok := pg.getRaw(key)
	if !ok {
		c, err := p.tmdbClient()
		if err != nil {
			return nil, err
		}
		var id int
		if kind == "movie" {
			if id, _, err = c.FindMovie(ctx, imdb); errors.Is(err, tmdb.ErrNotFound) {
				return &MorePage{InLibrary: []HeldTitle{}, ToAdd: []CreditRow{}}, nil
			}
		} else {
			var sh tmdb.TVShow
			sh, err = c.SearchTVBest(ctx, name, year)
			id = sh.ID
		}
		if err != nil {
			return nil, err
		}
		if recs, err = c.Recommendations(ctx, kind, id); err != nil {
			return nil, err
		}
		pg.putRaw(key, recs)
	}
	if _, err := v.Overview(); err != nil {
		return nil, err
	}
	v.mu.Lock()
	idx := v.idx
	v.mu.Unlock()
	films, shows := heldByName(idx)
	out := &MorePage{InLibrary: []HeldTitle{}, ToAdd: []CreditRow{}}
	for _, r := range recs {
		y := yearOf(r.ReleaseDate)
		if r.MediaType == "tv" {
			y = yearOf(r.FirstAirDate)
		}
		c := credited{PersonCredit: r, year: y}
		if held, ok := holds(c, films, shows); ok {
			out.InLibrary = append(out.InLibrary, held)
			continue
		}
		out.ToAdd = append(out.ToAdd, CreditRow{Kind: r.MediaType, TMDBID: r.ID, Title: c.title(), Year: y,
			Poster: r.PosterPath, Overview: r.Overview})
	}
	return out, nil
}

// heldByName indexes the library by folded title, as holds matches them.
func heldByName(idx *index) (map[string][]Film, map[string][]*seriesData) {
	films := map[string][]Film{}
	for _, f := range idx.all {
		films[foldName(f.Title)] = append(films[foldName(f.Title)], f)
	}
	shows := map[string][]*seriesData{}
	for _, sd := range idx.series {
		shows[foldName(sd.Name)] = append(shows[foldName(sd.Name)], sd)
	}
	return films, shows
}

type rawEntry struct {
	at   time.Time
	recs []tmdb.PersonCredit
}

// getRaw and putRaw keep TMDB lists for pageTTL, in memory and in the store.
func (pg *pages) getRaw(key string) ([]tmdb.PersonCredit, bool) {
	pg.mu.Lock()
	e, ok := pg.raw[key]
	pg.mu.Unlock()
	if ok && time.Since(e.at) < pageTTL {
		return e.recs, true
	}
	if pg.store == nil {
		return nil, false
	}
	var recs []tmdb.PersonCredit
	if data, ok := pg.store.CacheGet(key, pageTTL); ok && json.Unmarshal(data, &recs) == nil {
		return recs, true
	}
	return nil, false
}

func (pg *pages) putRaw(key string, recs []tmdb.PersonCredit) {
	pg.mu.Lock()
	if pg.raw == nil || len(pg.raw) >= pageCache {
		pg.raw = map[string]rawEntry{}
	}
	pg.raw[key] = rawEntry{at: time.Now(), recs: recs}
	pg.mu.Unlock()
	if pg.store != nil {
		if data, err := json.Marshal(recs); err == nil {
			pg.store.CachePut(key, data)
		}
	}
}
