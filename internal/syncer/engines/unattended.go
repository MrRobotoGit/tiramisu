package engines

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"tiramisu/internal/catalog/tmdb"
	"tiramisu/internal/library"
)

// The checks below are the syncs' own, for an add nobody watches: an add by hand trusts the
// user who chose the release.

// Resolved is what a picked candidate's link gives. Magnet carries the release's own trackers,
// File is its .torrent, nil when the link has none.
type Resolved struct {
	Hash   string
	Magnet string
	File   []byte
}

// ResolveCandidate is false when no hash is known at the end.
func ResolveCandidate(ctx context.Context, cfg SearchConfig, c Candidate) (Resolved, bool) {
	logf := searchLogger(cfg).Printf
	hash, src, ok := fetchRelease(ctx, newProwlarrClient(cfg.ProwlarrCfg), c.Hash, c.Name, c.DownloadURL, logf)
	if !ok {
		return Resolved{}, false
	}
	// No client: the add uploads the .torrent itself.
	return Resolved{Hash: hash, Magnet: releaseMagnetFrom(ctx, nil, hash, c.Name, src, logf), File: src.File}, true
}

// MovieChecks vets the candidates of one film; it asks TMDB for the film's names once.
type MovieChecks struct {
	engine      *MovieGoEngine
	names       movieFilenameValidator
	releaseMode string
}

// NewMovieChecks takes the movie_release_title_check and movie_filename_check settings.
func NewMovieChecks(cfg SearchConfig, releaseMode, fileMode, imdb string) *MovieChecks {
	logger := searchLogger(cfg)
	return &MovieChecks{
		engine:      &MovieGoEngine{weights: cfg.MovieWeights, logger: logger},
		names:       movieFilenameValidator{mode: fileMode, imdb: imdb, client: tmdb.NewClient(cfg.TMDBAPIKey), logger: logger},
		releaseMode: releaseMode,
	}
}

// Release reports whether the release's name may be the film's.
func (m *MovieChecks) Release(ctx context.Context, c Candidate) bool {
	return m.names.allowsRelease(ctx, m.releaseMode, c.ReleaseTitle, c.Hash)
}

// Files returns the one file to serve: the largest within the profile's sizes, if its name
// may be the film's.
func (m *MovieChecks) Files(ctx context.Context, c Candidate, files []library.FileStat) ([]library.FileStat, error) {
	valid := m.engine.filterVideoFiles(files, c.Is4K)
	if len(valid) == 0 {
		return nil, errors.New("no video file of an acceptable size")
	}
	sort.SliceStable(valid, func(i, j int) bool { return valid[i].Length > valid[j].Length })
	allowed := m.names.allows(ctx, valid[0].Path, c.ReleaseTitle, c.Hash)
	if err := ctx.Err(); err != nil { // an interrupted check answers yes
		return nil, err
	}
	if !allowed {
		return nil, fmt.Errorf("the file %q is another film", valid[0].Path)
	}
	return valid[:1], nil
}

// EpisodeChecks vets the files of a show's candidates.
type EpisodeChecks struct {
	engine *TVGoEngine
	show   string
	known  []string
}

// NewEpisodeChecks takes the show's names, its last episode out per season and its runtime.
func NewEpisodeChecks(cfg SearchConfig, show string, known []string, aired map[int]int, minutes int) *EpisodeChecks {
	e := NewShowSearcher(cfg).engine
	e.airedEps, e.showMinutes = aired, minutes
	return &EpisodeChecks{engine: e, show: show, known: known}
}

// Files returns the files that are episodes: for a pack, only those that name one that is
// out, in a season TMDB lists, and the specials that come with them.
func (s *EpisodeChecks) Files(ctx context.Context, c Candidate, files []library.FileStat) ([]library.FileStat, error) {
	var videos []FileStat
	for _, f := range files {
		if s.engine.isEpisodeFile(f, c.ReleaseTitle) && (c.Episode > 0 || f.Length <= tvMaxEpisodeSize) {
			videos = append(videos, f)
		}
	}
	if len(videos) == 0 {
		return nil, errors.New("no file large enough for an episode")
	}
	belongs := s.engine.releaseBelongsToShow(ctx, videos, s.known, s.show, c.ReleaseTitle)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !belongs {
		return nil, fmt.Errorf("the files do not belong to %s", s.show)
	}
	if c.Episode > 0 {
		return videos, nil
	}
	var out []FileStat
	regular := false
	for _, f := range videos {
		season, episode, ok := library.PackEpisode(f.Path)
		// "[1920x1080]" reads as season 1920: only a listed season is one, or the specials' 0.
		_, listed := s.engine.airedEps[season]
		if !ok || season > 0 && !listed || s.engine.beyondAired(season, episode) {
			continue
		}
		out = append(out, f)
		regular = regular || season > 0
	}
	if !regular { // a special only comes along with an episode
		return nil, errors.New("no file names an episode that is out")
	}
	return out, nil
}
