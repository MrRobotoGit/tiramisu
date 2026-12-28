package libraryview

import (
	"context"
	"fmt"
	"strings"
	"time"

	"tiramisu/internal/catalog/tmdb"
	"tiramisu/internal/metadb"
)

// airedTTL keeps a show's answer: the drawer and the button right after it ask the same.
const airedTTL = time.Hour

type airedEntry struct {
	at    time.Time
	codes []string
}

// airedAfter returns the episodes of the seasons on disk that come after the last one held
// and are already out. An episode TMDB gives no date, or a later one, does not exist yet.
func (v *View) airedAfter(ctx context.Context, sd *seriesData) ([]string, error) {
	if v.tmdb == nil {
		return nil, nil
	}
	top := map[int]int{}
	key := sd.Key
	for _, se := range sd.Seasons {
		if se.N > 0 {
			top[se.N] = len(se.Episodes)
			key += fmt.Sprintf("|%d:%d", se.N, len(se.Episodes))
		}
	}
	now := v.d.Now()
	v.airedMu.Lock()
	e, ok := v.aired[key]
	v.airedMu.Unlock()
	if ok && now.Sub(e.at) < airedTTL {
		return e.codes, nil
	}

	c, err := v.tmdb()
	if err != nil {
		return nil, err
	}
	id, err := v.showID(ctx, c, sd)
	if err != nil {
		return nil, err
	}
	details, err := c.TVDetails(ctx, id)
	if err != nil {
		return nil, err
	}
	if details.ID != id { // an error body decodes to an empty show: not "nothing has aired"
		return nil, fmt.Errorf("TMDB gave no details for show %d", id)
	}
	today := now.UTC().Format("2006-01-02")
	var codes []string
	for _, se := range details.Seasons {
		last, held := top[se.SeasonNumber]
		if !held || se.EpisodeCount <= last {
			continue
		}
		eps, err := c.TVSeasonEpisodes(ctx, id, se.SeasonNumber)
		if err != nil {
			return nil, err
		}
		for _, ep := range eps {
			if ep.EpisodeNumber > last && ep.AirDate != "" && ep.AirDate <= today {
				codes = append(codes, fmt.Sprintf("S%02dE%02d", se.SeasonNumber, ep.EpisodeNumber))
			}
		}
	}
	v.airedMu.Lock()
	if v.aired == nil || len(v.aired) >= pageCache {
		v.aired = map[string]airedEntry{}
	}
	v.aired[key] = airedEntry{at: now, codes: codes}
	v.airedMu.Unlock()
	return codes, nil
}

// showID is the show's TMDB id: by the IMDb id its episodes were stored with, which tells
// homonyms apart, else by name and year.
func (v *View) showID(ctx context.Context, c *tmdb.Client, sd *seriesData) (int, error) {
	if db, ok := v.d.DB.(interface {
		EpisodesByFilePath(string) ([]metadb.EpisodeEntry, error)
	}); ok {
		for _, it := range sd.items {
			rows, err := db.EpisodesByFilePath(it.Path)
			if err != nil {
				break
			}
			for _, r := range rows {
				if r.ShowIMDB != "" {
					sh, err := c.FindTVByIMDB(ctx, r.ShowIMDB)
					return sh.ID, err
				}
			}
		}
	}
	sh, err := c.SearchTVBest(ctx, sd.Name, sd.Year)
	return sh.ID, err
}

// SeriesAired is Series with the aired episodes past the last one on disk counted as missing.
// Without TMDB's answer the drawer shows what the disk says.
func (v *View) SeriesAired(ctx context.Context, key string) (*SeriesDetail, bool, error) {
	d, ok, err := v.Series(key)
	if err != nil || !ok {
		return d, ok, err
	}
	sd, _, ok, err := v.seriesData(key)
	if err != nil || !ok {
		return d, true, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	codes, err := v.airedAfter(ctx, sd)
	if err != nil {
		v.d.Logf("[Library] aired episodes of %s: %s", key, redact(err))
		return d, true, nil
	}
	if len(codes) == 0 {
		return d, true, nil
	}
	seasons := make([]Season, len(d.Seasons)) // the cached build keeps its own
	for i, se := range d.Seasons {
		se.Episodes = append([]string{}, se.Episodes...)
		for _, c := range codes {
			if s, e := codeEpisode(c); s == se.N {
				for len(se.Episodes) < e {
					se.Episodes = append(se.Episodes, "missing")
					d.Total++
				}
			}
		}
		seasons[i] = se
	}
	d.Seasons = seasons
	why := ranges(codes) + " aired, not on disk"
	d.Missing = strings.TrimPrefix(d.Missing+" · "+why, " · ")
	return d, true, nil
}

func codeEpisode(code string) (season, episode int) {
	fmt.Sscanf(code, "S%dE%d", &season, &episode)
	return season, episode
}
