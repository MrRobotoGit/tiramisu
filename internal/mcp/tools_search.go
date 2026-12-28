package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"tiramisu/internal/catalog/fetchcache"
	"tiramisu/internal/catalog/imdbsuggest"
	"tiramisu/internal/catalog/tmdb"
	"tiramisu/internal/config"
	"tiramisu/internal/library"
	"tiramisu/internal/musicimport"
	"tiramisu/internal/prowlarr"
	"tiramisu/internal/syncer/engines"
)

type realBackend struct {
	config func() *config.Config
	brainz *musicimport.MusicBrainz // one client: MusicBrainz is rate limited
	deezer *musicimport.Deezer      // the free-text album search: no key, 50 requests every 5 s
	imdb   *imdbsuggest.Client      // typo-tolerant fallback when TMDB's search finds nothing
	token  string                   // engine-internal token for the loopback Library API

	mb mbCache // MusicBrainz answers, a day each: it often answers 503
}

func (b *realBackend) tmdb() *tmdb.Client { return tmdb.NewClient(b.config().TMDBAPIKey) }

func (b *realBackend) SearchMovies(ctx context.Context, q, y string) ([]tmdb.Movie, error) {
	movies, err := b.tmdb().SearchMovies(ctx, q, y)
	if err != nil || len(movies) > 0 || b.imdb == nil {
		return movies, err
	}
	// TMDB matches words exactly: one typo finds nothing. IMDb's suggestions forgive it.
	for _, id := range suggestedIDs(ctx, b.imdb.Suggest, q, y, "movie", "tvMovie") {
		if found, _, err := b.tmdb().FindByIMDB(ctx, id); err == nil && len(found) > 0 {
			movies = append(movies, found[0])
		}
	}
	return movies, nil
}

func (b *realBackend) SearchTV(ctx context.Context, q, y string) ([]tmdb.TVShow, error) {
	shows, err := b.tmdb().SearchTV(ctx, q, y)
	if err != nil || len(shows) > 0 || b.imdb == nil {
		return shows, err
	}
	for _, id := range suggestedIDs(ctx, b.imdb.Suggest, q, y, "tvSeries", "tvMiniSeries") {
		if _, found, err := b.tmdb().FindByIMDB(ctx, id); err == nil && len(found) > 0 {
			shows = append(shows, found[0])
		}
	}
	return shows, nil
}

// suggestedIDs are the IMDb ids of the first maxResolve suggestions of one of kinds (and of
// year when given). A failing IMDb is no fallback, not an error: the search found nothing.
func suggestedIDs(ctx context.Context, suggest func(context.Context, string) ([]imdbsuggest.Suggestion, error), q, y string, kinds ...string) []string {
	got, err := suggest(ctx, q)
	if err != nil {
		searchLog.Printf("IMDb suggestions for %q: %v", q, err)
		return nil
	}
	var ids []string
	for _, s := range got {
		if len(ids) == maxResolve {
			break
		}
		if !slices.Contains(kinds, s.Kind) || (y != "" && strconv.Itoa(s.Year) != y) {
			continue
		}
		ids = append(ids, s.IMDB)
	}
	return ids
}

var searchLog = log.New(os.Stdout, "[MCPSearch] ", log.LstdFlags)

func (b *realBackend) MovieIMDB(ctx context.Context, id int) (string, error) {
	return b.tmdb().ExternalIDs(ctx, id)
}

func (b *realBackend) ShowIMDB(ctx context.Context, id int) (string, error) {
	return b.tmdb().TVExternalIDs(ctx, id)
}

func (b *realBackend) SearchMovie(ctx context.Context, cfg engines.SearchConfig, imdb, title string, year int) (engines.SearchResult, error) {
	return engines.NewMovieSearcher(cfg).Search(ctx, imdb, title, year)
}

func (b *realBackend) SearchShow(ctx context.Context, cfg engines.SearchConfig, imdb string, tmdbID int, seasons ...int) (engines.SearchResult, error) {
	return engines.NewShowSearcher(cfg).Search(ctx, imdb, tmdbID, seasons...)
}

func (b *realBackend) ShowTitles(ctx context.Context, cfg engines.SearchConfig, tmdbID int) (string, string, []string, error) {
	details, known, err := engines.NewShowSearcher(cfg).KnownTitles(ctx, tmdbID)
	if err != nil {
		return "", "", nil, err
	}
	name := details.Name
	if name == "" {
		name = details.OriginalName
	}
	return name, details.FirstAirDate, known, nil
}

// ShowSeasonEpisodeCounts returns TMDB's episode count per season for the manual
// add path, which uses it to refuse absolute numbers past a season's run.
func (b *realBackend) ShowSeasonEpisodeCounts(ctx context.Context, cfg engines.SearchConfig, tmdbID int) (map[int]int, error) {
	details, _, err := engines.NewShowSearcher(cfg).KnownTitles(ctx, tmdbID)
	if err != nil {
		return nil, err
	}
	counts := map[int]int{}
	for _, sd := range details.Seasons {
		if sd.SeasonNumber >= 0 && sd.EpisodeCount > 0 {
			counts[sd.SeasonNumber] = sd.EpisodeCount
		}
	}
	return counts, nil
}

func (b *realBackend) ShowMatcher(cfg engines.SearchConfig, show string, known []string, release string) func([]string) error {
	return engines.NewShowSearcher(cfg).ShowMatcher(show, known, release)
}

func (b *realBackend) FetchTorrent(ctx context.Context, cfg engines.SearchConfig, url string) (library.TorrentSource, error) {
	if !cfg.ProwlarrCfg.Enabled {
		return library.TorrentSource{}, fmt.Errorf("prowlarr is not configured")
	}
	return prowlarr.NewClient(cfg.ProwlarrCfg).FetchTorrent(ctx, url)
}

type ResolveInput struct {
	Query string `json:"query" jsonschema:"title to look up"`
	Year  int    `json:"year,omitempty" jsonschema:"release or first-air year, narrows the match"`
	Type  string `json:"type" jsonschema:"movie or tv"`
}

type Title struct {
	Title        string `json:"title"`
	Year         int    `json:"year,omitempty"`
	IMDB         string `json:"imdb,omitempty"`
	TMDBID       int    `json:"tmdb_id"`
	FirstAirDate string `json:"first_air_date,omitempty"`
	Poster       string `json:"poster,omitempty"` // TMDB poster path, for image.tmdb.org
	Overview     string `json:"overview,omitempty"`
}

type ResolveOutput struct {
	Results []Title `json:"results"`
	// Warnings name results whose IMDb id TMDB failed to give: retry, it is not absent.
	Warnings []string `json:"warnings,omitempty"`
}

const maxResolve = 5

func yearOf(date string) int {
	if len(date) < 4 {
		return 0
	}
	y, _ := strconv.Atoi(date[:4])
	return y
}

func (s *server) registerSearch(srv *sdk.Server) {
	sdk.AddTool(srv, &sdk.Tool{
		Name:        "resolve_title",
		Description: "Find a movie or show on TMDB and return its IMDb id (and TMDB id and first-air date for shows), poster path and plot summary. The first step before search_releases.",
	}, s.resolveTitle)
	sdk.AddTool(srv, &sdk.Tool{
		Name:        "search_releases",
		Description: "Start a release search with the deployment's own scoring profile (the same pipeline as the sync: Prowlarr + Torrentio, gates, score). Returns a job_id; poll get_job. Takes minutes on slow indexers.",
	}, s.searchReleases)
	sdk.AddTool(srv, &sdk.Tool{
		Name:        "get_job",
		Description: "Report a job started by search_releases, add_release, search_album, add_album, inspect_torrent or add_audio. Waits up to wait_seconds for it to finish.",
	}, s.getJob)
	sdk.AddTool(srv, &sdk.Tool{
		Name:        "cancel_job",
		Description: "Stop a running search_releases, search_album or inspect_torrent job and free its slot. Adds cannot be cancelled.",
	}, s.cancelJob)
}

func (s *server) cancelJob(_ context.Context, _ *sdk.CallToolRequest, in CancelInput) (*sdk.CallToolResult, CancelOutput, error) {
	if err := s.jobs.Cancel(in.JobID); err != nil {
		return errResult(err), CancelOutput{}, nil
	}
	return nil, CancelOutput{JobID: in.JobID, Cancelled: true}, nil
}

func (s *server) resolveTitle(ctx context.Context, _ *sdk.CallToolRequest, in ResolveInput) (*sdk.CallToolResult, ResolveOutput, error) {
	year := ""
	if in.Year > 0 {
		year = strconv.Itoa(in.Year)
	}
	out := ResolveOutput{Results: []Title{}}
	switch in.Type {
	case "movie":
		movies, err := s.deps.Backend.SearchMovies(ctx, in.Query, year)
		if err != nil {
			return errResult(upstreamError{fmt.Errorf("tmdb search: %w", err)}), out, nil
		}
		for i, m := range movies {
			if i == maxResolve {
				break
			}
			imdb, err := s.deps.Backend.MovieIMDB(ctx, m.ID)
			if err != nil {
				out.Warnings = append(out.Warnings, fmt.Sprintf("IMDb id of %s unavailable: %v", m.Title, err))
			}
			out.Results = append(out.Results, Title{Title: m.Title, Year: yearOf(m.ReleaseDate), IMDB: imdb, TMDBID: m.ID, Poster: m.PosterPath, Overview: m.Overview})
		}
	case "tv":
		shows, err := s.deps.Backend.SearchTV(ctx, in.Query, year)
		if err != nil {
			return errResult(upstreamError{fmt.Errorf("tmdb search: %w", err)}), out, nil
		}
		for i, sh := range shows {
			if i == maxResolve {
				break
			}
			imdb, err := s.deps.Backend.ShowIMDB(ctx, sh.ID)
			if err != nil {
				out.Warnings = append(out.Warnings, fmt.Sprintf("IMDb id of %s unavailable: %v", sh.Name, err))
			}
			out.Results = append(out.Results, Title{Title: sh.Name, Year: yearOf(sh.FirstAirDate), IMDB: imdb, TMDBID: sh.ID, FirstAirDate: sh.FirstAirDate, Poster: sh.PosterPath, Overview: sh.Overview})
		}
	default:
		return errResult(fmt.Errorf("type must be movie or tv, got %q", in.Type)), out, nil
	}
	return nil, out, nil
}

type SearchInput struct {
	IMDB      string         `json:"imdb" jsonschema:"IMDb id from resolve_title"`
	Type      string         `json:"type" jsonschema:"movie or tv"`
	Title     string         `json:"title,omitempty" jsonschema:"movie: required, from resolve_title; becomes the file name"`
	Year      int            `json:"year,omitempty" jsonschema:"movie: required, from resolve_title"`
	TMDBID    int            `json:"tmdb_id,omitempty" jsonschema:"required for tv"`
	Seasons   []int          `json:"seasons,omitempty" jsonschema:"tv: seasons to search; default the last two"`
	Overrides map[string]any `json:"overrides,omitempty" jsonschema:"ONLY when the user explicitly asked to change the scoring profile. Partial {movies:{...},tv:{...},language:{...}} with config.json field names; applies to this search only"`
}

type JobStarted struct {
	JobID string `json:"job_id"`
}

// searchJob is what an add needs from the search that found the release.
type searchJob struct {
	Type    string
	IMDB    string
	Title   string
	Year    int
	TMDBID  int
	Config  engines.SearchConfig
	Result  engines.SearchResult
	Applied map[string]any
}

type SearchView struct {
	Type             string                          `json:"type"`
	Candidates       []engines.Candidate             `json:"candidates"`
	Complete         bool                            `json:"complete"`
	HadRaw           bool                            `json:"had_raw"`
	Raw              int                             `json:"raw,omitempty"`    // movies: releases found before the gates
	RawBy            map[string]int                  `json:"raw_by,omitempty"` // movies: what each source returned
	Seasons          map[string]engines.SeasonStatus `json:"seasons,omitempty"`
	Show             string                          `json:"show,omitempty"`
	OverridesApplied map[string]any                  `json:"overrides_applied,omitempty"`
}

type CancelInput struct {
	JobID string `json:"job_id"`
}

type CancelOutput struct {
	JobID     string `json:"job_id"`
	Cancelled bool   `json:"cancelled"`
}

type JobInput struct {
	JobID       string `json:"job_id"`
	WaitSeconds int    `json:"wait_seconds,omitempty" jsonschema:"wait up to this many seconds (max 25) for the job to finish"`
}

type JobOutput struct {
	JobID   string                    `json:"job_id"`
	Kind    string                    `json:"kind"`
	Status  string                    `json:"status"`
	Error   string                    `json:"error,omitempty"`
	Search  *SearchView               `json:"search,omitempty"`
	Add     *library.AddResponse      `json:"add,omitempty"`
	Audio   *library.AudioAddResponse `json:"audio,omitempty"`
	Inspect *library.InspectResponse  `json:"inspect,omitempty"`
	Album   *AlbumSearchView          `json:"album,omitempty"`
	Added   *AlbumAdded               `json:"album_added,omitempty"`
	Pack    *musicimport.PackSplit    `json:"pack,omitempty"`
}

func (s *server) searchReleases(_ context.Context, _ *sdk.CallToolRequest, in SearchInput) (*sdk.CallToolResult, JobStarted, error) {
	if in.IMDB == "" {
		return errResult(fmt.Errorf("imdb is required")), JobStarted{}, nil
	}
	switch in.Type {
	case "movie":
		// add_release builds the movie filename from these: they must come from resolve_title.
		if strings.TrimSpace(in.Title) == "" || in.Year == 0 {
			return errResult(fmt.Errorf("title and year are required for a movie: resolve_title returns them")), JobStarted{}, nil
		}
	case "tv":
		if in.TMDBID == 0 {
			return errResult(fmt.Errorf("tmdb_id is required for tv: resolve_title returns it")), JobStarted{}, nil
		}
	default:
		return errResult(fmt.Errorf("type must be movie or tv, got %q", in.Type)), JobStarted{}, nil
	}
	var raw json.RawMessage
	if len(in.Overrides) > 0 {
		raw, _ = json.Marshal(in.Overrides)
	}
	cfg, applied, err := engines.ApplyOverrides(s.searchConfig(), raw)
	if err != nil {
		return errResult(err), JobStarted{}, nil
	}
	sj := &searchJob{Type: in.Type, IMDB: in.IMDB, Title: in.Title, Year: in.Year, TMDBID: in.TMDBID, Config: cfg}
	if applied != nil {
		sj.Applied = in.Overrides
	}
	job, err := s.jobs.Start("search", func(ctx context.Context) (any, error) {
		// The same title searched again within minutes (other filters, Back to profile) reads
		// the indexers' answers back instead of asking them again.
		ctx = fetchcache.With(ctx)
		var err error
		if in.Type == "movie" {
			sj.Result, err = s.deps.Backend.SearchMovie(ctx, cfg, in.IMDB, in.Title, in.Year)
		} else {
			sj.Result, err = s.deps.Backend.SearchShow(ctx, cfg, in.IMDB, in.TMDBID, in.Seasons...)
		}
		if err != nil {
			return nil, err
		}
		return sj, nil
	})
	if err != nil {
		return errResult(err), JobStarted{}, nil
	}
	return nil, JobStarted{JobID: job.ID}, nil
}

func (s *server) getJob(ctx context.Context, _ *sdk.CallToolRequest, in JobInput) (*sdk.CallToolResult, JobOutput, error) {
	wait := min(time.Duration(in.WaitSeconds)*time.Second, maxWait)
	snap, err := s.jobs.Wait(ctx, in.JobID, wait)
	if err != nil {
		return errResult(err), JobOutput{}, nil
	}
	out := JobOutput{JobID: snap.ID, Kind: snap.Kind, Status: snap.Status}
	if snap.Err != nil {
		out.Error = snap.Err.Error()
	}
	switch r := snap.Result.(type) {
	case *searchJob:
		view := &SearchView{
			Type: r.Type, Candidates: r.Result.Candidates, Complete: r.Result.Complete,
			HadRaw: r.Result.HadRaw, Raw: r.Result.Raw, RawBy: r.Result.RawBy, Show: r.Result.ShowName, OverridesApplied: r.Applied,
		}
		if len(r.Result.Seasons) > 0 {
			view.Seasons = map[string]engines.SeasonStatus{}
			for n, st := range r.Result.Seasons {
				view.Seasons[strconv.Itoa(n)] = st
			}
		}
		out.Search = view
	case *library.AddResponse:
		out.Add = r
	case *library.AudioAddResponse:
		out.Audio = r
	case *library.InspectResponse:
		out.Inspect = r
	case *albumJob:
		out.Album = s.albumView(r)
	case *AlbumAdded:
		out.Added = r
	case *musicimport.PackSplit:
		out.Pack = r
	}
	return nil, out, nil
}
