package libraryview

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"tiramisu/internal/catalog/tmdb"
	"tiramisu/internal/library"
	"tiramisu/internal/metadb"
	"tiramisu/internal/syncer/engines"
)

// seriesData is one show of the last build, with its episodes.
type seriesData struct {
	Show
	items       []library.Item
	holes, dead []string // SxxEyy codes: missing between episodes, removed for no peers
	why         string
}

// SeriesDetail is the drawer of one show.
type SeriesDetail struct {
	Show
	Tags      []string      `json:"tags"`
	Missing   string        `json:"missing,omitempty"`
	Size      int64         `json:"size"`
	OnDisk    int           `json:"on_disk"`
	Failing   int           `json:"failing"` // releases with failed reachability checks
	LastFail  int64         `json:"last_fail,omitempty"`
	Instant   int           `json:"instant"` // episodes whose head and tail are on SSD
	Creator   string        `json:"creator,omitempty"`
	People    []tmdb.Credit `json:"people,omitempty"` // the creators, with the ids their pages take
	Cast      []tmdb.Credit `json:"cast,omitempty"`   // the first billed actors
	Plot      string        `json:"plot,omitempty"`   // TMDB's overview
	OpenIn    string        `json:"open_in,omitempty"`
	OpenURL   string        `json:"open_url,omitempty"`
	CanSearch bool          `json:"can_search"` // a TV sync to search with is wired and free to run
}

func (v *View) seriesData(key string) (*seriesData, *index, bool, error) {
	return v.seriesDataFrom(key, v.Overview)
}

// seriesFresh reads the show from a build that began now: an action must not act on paths
// the sync replaced since the cached build.
func (v *View) seriesFresh(key string) (*seriesData, *index, bool, error) {
	return v.seriesDataFrom(key, v.Fresh)
}

func (v *View) seriesDataFrom(key string, get func() (*Overview, error)) (*seriesData, *index, bool, error) {
	if _, err := get(); err != nil {
		return nil, nil, false, err
	}
	v.mu.Lock()
	idx := v.idx
	v.mu.Unlock()
	sd, ok := idx.series[key]
	return sd, idx, ok, nil
}

// Series returns the drawer of a show by its folder name; false when unknown.
func (v *View) Series(key string) (*SeriesDetail, bool, error) {
	sd, idx, ok, err := v.seriesData(key)
	if err != nil || !ok {
		return nil, false, err
	}
	d := &SeriesDetail{Show: sd.Show, Missing: sd.why, Tags: []string{}}
	warm := v.d.Warm()
	hashes := map[string]bool{}
	var latest library.Item
	var latestNS int64 = -1
	for _, it := range sd.items {
		d.Size += it.Size
		d.OnDisk++
		hashes[strings.ToLower(it.Hash)] = true
		if warm != nil && it.Hash != "" {
			if _, head, tail := warm.Peek(it.Hash, it.FileIndex); head && tail {
				d.Instant++
			}
		}
		if m := mtimeNS(it.Path); m > latestNS {
			latest, latestNS = it, m
		}
	}
	for h := range hashes {
		if f, ok := idx.failures[h]; ok {
			d.Failing++
			d.LastFail = max(d.LastFail, f.Last)
		}
	}
	if latestNS >= 0 {
		if _, res := library.DisplayTitle(filepath.Base(latest.Path)); res != "" {
			d.Tags = append(d.Tags, res)
		}
		d.Tags = append(d.Tags, videoTags(filepath.Base(latest.Path))...)
	}
	d.OpenIn, d.OpenURL = v.openLink(sd.Name)
	_, err = v.focuser()
	d.CanSearch = err == nil
	return d, true, nil
}

type focuser interface {
	Focus(engines.FocusRequest) bool
}

var errNoTVSync = errors.New("the TV sync is not available")

// focuser returns the TV sync's Focus, or why a search cannot be asked for now.
func (v *View) focuser() (focuser, error) {
	if v.d.TV == nil {
		return nil, errNoTVSync
	}
	if v.d.TVHeld != nil {
		if master := v.d.TVHeld(); master != "" {
			return nil, fmt.Errorf("the TV sync is off while %s sends you its library", master)
		}
	}
	f, ok := v.d.TV().(focuser)
	if !ok || f == nil {
		return nil, errNoTVSync
	}
	return f, nil
}

// SeriesAction is what an action did, for the page's notice.
type SeriesAction struct {
	Name        string   `json:"name"`
	Seasons     []int    `json:"seasons,omitempty"`
	Started     bool     `json:"started"` // false: queued behind the TV sync in progress
	Removed     int      `json:"removed,omitempty"`
	Blacklisted int      `json:"blacklisted,omitempty"` // releases kept out by Replace
	Warnings    []string `json:"warnings,omitempty"`
}

// ErrUnknownShow: the key names no show of the library.
var ErrUnknownShow = errors.New("no such show in the library")

// FindMissing searches the show now, only the seasons with holes or with episodes already
// aired after the last one on disk.
func (v *View) FindMissing(key string) (*SeriesAction, error) {
	sd, _, ok, err := v.seriesFresh(key)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrUnknownShow
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	aired, airedErr := v.airedAfter(ctx, sd)
	if airedErr != nil {
		v.d.Logf("[Library] aired episodes of %s: %s", key, redact(airedErr))
	}
	seasons := codeSeasons(append(append(append([]string{}, sd.holes...), sd.dead...), aired...))
	switch {
	case len(seasons) == 0 && airedErr != nil:
		return nil, errors.New("no episode is missing between the ones on disk, and TMDB did not say which later ones have aired; try again in a moment")
	case len(seasons) == 0:
		return nil, errors.New("no aired episode is missing from the seasons on disk")
	}
	f, err := v.focuser()
	if err != nil {
		return nil, err
	}
	started := f.Focus(engines.FocusRequest{Key: key, Name: sd.Name, Entries: entries(sd.items), Seasons: seasons, Held: v.d.TVHeld})
	return &SeriesAction{Name: sd.Name, Seasons: seasons, Started: started}, nil
}

// ReplaceRelease keeps the show's current releases out (by hash, not by title: the show stays
// wanted) and searches every season again with its episodes counted as absent. Nothing is
// removed first: an episode is swapped only when a new release lands, so a search that finds
// nothing leaves the show playable as it was.
func (v *View) ReplaceRelease(ctx context.Context, key string) (*SeriesAction, error) {
	sd, _, ok, err := v.seriesFresh(key)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrUnknownShow
	}
	if v.d.BlacklistHash == nil {
		return nil, errors.New("the blacklist is not available")
	}
	if err := v.localChange(); err != nil {
		return nil, err
	}
	f, err := v.focuser()
	if err != nil {
		return nil, err
	}
	act := &SeriesAction{Name: sd.Name, Seasons: codeSeasonsOf(sd.items)}
	done := map[string]bool{}
	for _, it := range sd.items {
		h := strings.ToLower(it.Hash)
		if h == "" || done[h] {
			continue
		}
		done[h] = true
		if err := v.d.BlacklistHash(h); err != nil {
			act.Warnings = append(act.Warnings, fmt.Sprintf("release %s not blacklisted: %v", h[:min(8, len(h))], err))
			continue
		}
		act.Blacklisted++
	}
	if act.Blacklisted == 0 {
		return act, errors.New("no release could be blacklisted")
	}
	act.Started = f.Focus(engines.FocusRequest{Key: key, Name: sd.Name, Entries: entries(sd.items), Seasons: act.Seasons,
		Replace: true, Held: v.d.TVHeld})
	return act, nil
}

// RemoveSeries removes every episode and blacklists the releases and the show's title, so the
// TV sync does not add it back.
func (v *View) RemoveSeries(ctx context.Context, key string) (*SeriesAction, error) {
	sd, _, ok, err := v.seriesFresh(key)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrUnknownShow
	}
	if v.d.Remove == nil {
		return nil, errors.New("removal is not available")
	}
	if err := v.localChange(); err != nil {
		return nil, err
	}
	act := &SeriesAction{Name: sd.Name}
	for _, it := range sd.items {
		resp, err := v.d.Remove(ctx, library.RemoveRequest{Path: it.Path, Blacklist: true})
		if err != nil {
			act.Warnings = append(act.Warnings, fmt.Sprintf("%s: %v", filepath.Base(it.Path), err))
			continue
		}
		act.Removed += len(resp.Removed)
		act.Warnings = append(act.Warnings, resp.Warnings...)
		act.Warnings = append(act.Warnings, resp.TorrentErrors...)
	}
	if act.Removed == 0 {
		return act, errors.New("no episode could be removed")
	}
	return act, nil
}

// localChange refuses a removal or a replacement while the node's library comes from a master.
func (v *View) localChange() error {
	if v.d.LocalChange == nil {
		return nil
	}
	return v.d.LocalChange("tv", false)
}

func entries(items []library.Item) []metadb.EpisodeEntry {
	out := make([]metadb.EpisodeEntry, 0, len(items))
	for _, it := range items {
		out = append(out, metadb.EpisodeEntry{FilePath: it.Path, Hash: it.Hash})
	}
	return out
}

// codeSeasons lists the seasons of SxxEyy codes.
func codeSeasons(codes []string) []int {
	seen := map[int]bool{}
	for _, c := range codes {
		var s, e int
		if n, _ := fmt.Sscanf(c, "S%dE%d", &s, &e); n == 2 && s > 0 {
			seen[s] = true
		}
	}
	return sortedKeys(seen)
}

func codeSeasonsOf(items []library.Item) []int {
	seen := map[int]bool{}
	for _, it := range items {
		if n := seasonOf(it.FusePath, it.Season); n > 0 {
			seen[n] = true
		}
	}
	return sortedKeys(seen)
}

func sortedKeys(m map[int]bool) []int {
	out := make([]int, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Ints(out)
	return out
}

// hasShow reports a show of the last build and its name and year, for the image route.
func (v *View) hasShow(key string) (string, string, bool) {
	if _, err := v.Overview(); err != nil {
		return "", "", false
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	sd, ok := v.idx.series[key]
	if !ok {
		return "", "", false
	}
	return sd.Name, sd.Year, true
}

// hasAlbum reports an album of the last build.
func (v *View) hasAlbum(artist, album string) bool {
	if album == "" {
		return false
	}
	if _, err := v.Overview(); err != nil {
		return false
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, a := range v.idx.albums {
		if a.Artist == artist && a.Album == album {
			return true
		}
	}
	return false
}
