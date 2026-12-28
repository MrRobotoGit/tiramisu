// Package releases is the search and the add of one release, shared by the MCP tools and by the
// titles a paired app asks for: same profile, same file checks.
package releases

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"

	"tiramisu/internal/catalog/tmdb"
	"tiramisu/internal/config"
	"tiramisu/internal/library"
	"tiramisu/internal/prowlarr"
	"tiramisu/internal/syncer/engines"
)

// SearchConfig is the live profile, translated as the syncers translate it. A nil blacklist
// filters nothing.
func SearchConfig(c *config.Config, blacklist engines.BlacklistStore, logger *log.Logger) engines.SearchConfig {
	return engines.SearchConfig{
		TMDBAPIKey:   c.TMDBAPIKey,
		TorrentioURL: c.TorrentioURL,
		ProwlarrCfg:  c.Prowlarr,
		Language:     c.Language,
		MovieWeights: c.QualityScoringConfig.MovieWeights(),
		TVWeights:    c.QualityScoringConfig.TVWeights(),
		Blacklist:    blacklist,
		Logger:       logger,
	}
}

// Target is the title a release is filed under.
type Target struct {
	Type  string // movie or tv
	IMDB  string
	Title string // movies: a show is filed under the name its search found
	Year  int
}

// Request files candidate c of the search res. TV callers still set AcceptFiles.
func Request(t Target, res engines.SearchResult, c engines.Candidate) library.AddRequest {
	is4K := c.Is4K
	req := library.AddRequest{Type: t.Type, Hash: c.Hash, ReleaseTitle: c.ReleaseTitle, Is4K: &is4K}
	if t.Type == "movie" {
		req.Title, req.Year, req.IMDB = t.Title, t.Year, t.IMDB
		return req
	}
	req.Title, req.FirstAirDate = res.ShowName, res.FirstAirDate
	req.Season, req.Episode, req.QualityScore = c.Season, c.Episode, c.QualityScore
	req.SeasonEpisodeCounts = res.SeasonEpisodeCounts
	return req
}

// Source is the network side: TMDB, the indexers, the release file.
type Source struct{}

func (Source) SearchMovie(ctx context.Context, cfg engines.SearchConfig, imdb, title string, year int) (engines.SearchResult, error) {
	return engines.NewMovieSearcher(cfg).Search(ctx, imdb, title, year)
}

func (Source) SearchShow(ctx context.Context, cfg engines.SearchConfig, imdb string, tmdbID int, seasons ...int) (engines.SearchResult, error) {
	return engines.NewShowSearcher(cfg).Search(ctx, imdb, tmdbID, seasons...)
}

func (Source) ShowTitles(ctx context.Context, cfg engines.SearchConfig, tmdbID int) (string, string, []string, error) {
	details, known, err := engines.NewShowSearcher(cfg).KnownTitles(ctx, tmdbID)
	if err != nil {
		return "", "", nil, err
	}
	return showName(details), details.FirstAirDate, known, nil
}

// ShowSeasonEpisodeCounts returns TMDB's episode count per season for the manual
// add path, which uses it to refuse absolute numbers past a season's run.
func (Source) ShowSeasonEpisodeCounts(ctx context.Context, cfg engines.SearchConfig, tmdbID int) (map[int]int, error) {
	details, _, err := engines.NewShowSearcher(cfg).KnownTitles(ctx, tmdbID)
	if err != nil {
		return nil, err
	}
	return SeasonEpisodeCounts(details), nil
}

// SeasonEpisodeCounts maps each season number TMDB knows to its episode count.
func SeasonEpisodeCounts(details *tmdb.TVDetail) map[int]int {
	counts := map[int]int{}
	for _, sd := range details.Seasons {
		if sd.SeasonNumber >= 0 && sd.EpisodeCount > 0 {
			counts[sd.SeasonNumber] = sd.EpisodeCount
		}
	}
	return counts
}

func showName(d *tmdb.TVDetail) string {
	if d.Name != "" {
		return d.Name
	}
	return d.OriginalName
}

func (Source) ShowMatcher(cfg engines.SearchConfig, show string, known []string, release string) func([]string) error {
	return engines.NewShowSearcher(cfg).ShowMatcher(show, known, release)
}

func (Source) FetchTorrent(ctx context.Context, cfg engines.SearchConfig, url string) (library.TorrentSource, error) {
	if !cfg.ProwlarrCfg.Enabled {
		return library.TorrentSource{}, fmt.Errorf("prowlarr is not configured")
	}
	return prowlarr.NewClient(cfg.ProwlarrCfg).FetchTorrent(ctx, url)
}

var (
	// ErrUnknownTitle: TMDB does not know the id, or gives no IMDb id for it.
	ErrUnknownTitle = errors.New("title not found on TMDB")
	// ErrIDsDisagree: the two ids given name two titles.
	ErrIDsDisagree = errors.New("the TMDB id and the IMDb id are of two different titles")
)

// Movie is a film as TMDB names it.
type Movie struct {
	TMDBID int
	IMDB   string
	Title  string
	Year   int
}

// Movie resolves a film from either id. With both, ErrIDsDisagree when TMDB gives the IMDb
// id to another title; one TMDB does not know is replaced by its own.
func (Source) Movie(ctx context.Context, cfg engines.SearchConfig, tmdbID int, imdb string) (Movie, error) {
	c := tmdb.NewClient(cfg.TMDBAPIKey)
	m := Movie{TMDBID: tmdbID, IMDB: imdb}
	var date string
	if tmdbID == 0 {
		found, _, err := c.FindByIMDB(ctx, imdb)
		if err != nil {
			return Movie{}, fmt.Errorf("tmdb lookup of %s: %w", imdb, err)
		}
		if len(found) == 0 {
			return Movie{}, fmt.Errorf("movie %s: %w", imdb, ErrUnknownTitle)
		}
		m.TMDBID, m.Title, date = found[0].ID, found[0].Title, found[0].ReleaseDate
	} else {
		d, err := c.MovieDetails(ctx, tmdbID)
		if err != nil {
			return Movie{}, fmt.Errorf("tmdb details for %d: %w", tmdbID, err)
		}
		m.Title, date = d.Title, d.ReleaseDate
		if m.IMDB, err = ownIMDB(ctx, c, "movie", tmdbID, imdb); err != nil {
			return Movie{}, err
		}
	}
	if len(date) >= 4 {
		m.Year, _ = strconv.Atoi(date[:4])
	}
	if m.Title == "" || m.IMDB == "" || m.Year == 0 {
		return Movie{}, fmt.Errorf("movie %d (title %q, imdb %q, date %q): %w", m.TMDBID, m.Title, m.IMDB, date, ErrUnknownTitle)
	}
	return m, nil
}

// HomeReleaseAllowed applies the MovieRequireHomeRelease setting to a film.
func (Source) HomeReleaseAllowed(ctx context.Context, cfg engines.SearchConfig, required bool, m Movie) bool {
	return engines.HomeReleaseAllowed(ctx, cfg, required, m.TMDBID, m.IMDB)
}

// Resolve completes a picked candidate from its link.
func (Source) Resolve(ctx context.Context, cfg engines.SearchConfig, c engines.Candidate) (engines.Resolved, bool) {
	return engines.ResolveCandidate(ctx, cfg, c)
}

// MovieChecks are the movie sync's checks on a release and on the file it would serve.
type MovieChecks interface {
	Release(ctx context.Context, c engines.Candidate) bool
	Files(ctx context.Context, c engines.Candidate, files []library.FileStat) ([]library.FileStat, error)
}

func (Source) MovieChecks(cfg engines.SearchConfig, releaseMode, fileMode string, m Movie) MovieChecks {
	return engines.NewMovieChecks(cfg, releaseMode, fileMode, m.IMDB)
}

// EpisodeChecks are the TV sync's checks on the files of a release.
type EpisodeChecks interface {
	Files(ctx context.Context, c engines.Candidate, files []library.FileStat) ([]library.FileStat, error)
}

func (Source) EpisodeChecks(cfg engines.SearchConfig, sh Show, known []string) EpisodeChecks {
	return engines.NewEpisodeChecks(cfg, sh.Name, known, sh.Aired, sh.Minutes)
}

// Show is a series as TMDB names it, with the last episode out per season.
type Show struct {
	TMDBID       int
	IMDB         string
	Name         string
	FirstAirDate string
	Aired        map[int]int
	Minutes      int // an episode's runtime, 0 when unknown
}

// Show resolves a series from either id, like Movie.
func (Source) Show(ctx context.Context, cfg engines.SearchConfig, tmdbID int, imdb string) (Show, error) {
	c := tmdb.NewClient(cfg.TMDBAPIKey)
	sh := Show{TMDBID: tmdbID, IMDB: imdb}
	if tmdbID == 0 {
		_, found, err := c.FindByIMDB(ctx, imdb)
		if err != nil {
			return Show{}, fmt.Errorf("tmdb lookup of %s: %w", imdb, err)
		}
		if len(found) == 0 {
			return Show{}, fmt.Errorf("show %s: %w", imdb, ErrUnknownTitle)
		}
		sh.TMDBID = found[0].ID
	} else {
		var err error
		if sh.IMDB, err = ownIMDB(ctx, c, "tv", tmdbID, imdb); err != nil {
			return Show{}, err
		}
	}
	d, err := c.TVDetails(ctx, sh.TMDBID)
	if err != nil {
		return Show{}, fmt.Errorf("tmdb details for %d: %w", sh.TMDBID, err)
	}
	sh.Name, sh.FirstAirDate, sh.Minutes = showName(d), d.FirstAirDate, d.RuntimeMinutes()
	if sh.Name == "" || sh.IMDB == "" {
		return Show{}, fmt.Errorf("show %d (name %q, imdb %q): %w", sh.TMDBID, sh.Name, sh.IMDB, ErrUnknownTitle)
	}
	sh.Aired = engines.NewShowSearcher(cfg).Aired(ctx, sh.TMDBID, d)
	return sh, nil
}

// ownIMDB is TMDB's IMDb id for the title, or the one given when TMDB has none.
func ownIMDB(ctx context.Context, c *tmdb.Client, kind string, tmdbID int, given string) (string, error) {
	lookup := c.ExternalIDs
	if kind == "tv" {
		lookup = c.TVExternalIDs
	}
	own, err := lookup(ctx, tmdbID)
	if given == "" && err != nil {
		return "", fmt.Errorf("tmdb ids for %d: %w", tmdbID, err)
	}
	if given == "" || own == given {
		return own, nil
	}
	movies, shows, err := c.FindByIMDB(ctx, given)
	if err != nil {
		return "", fmt.Errorf("tmdb lookup of %s: %w", given, err)
	}
	var same, other bool
	for _, m := range movies {
		same, other = same || kind == "movie" && m.ID == tmdbID, true
	}
	for _, sh := range shows {
		same, other = same || kind == "tv" && sh.ID == tmdbID, true
	}
	if other && !same {
		return "", fmt.Errorf("%s %d, %s: %w", kind, tmdbID, given, ErrIDsDisagree)
	}
	if own == "" {
		return given, nil
	}
	return own, nil
}
