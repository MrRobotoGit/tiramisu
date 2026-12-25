package tmdb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"time"

	"golang.org/x/time/rate"

	"tiramisu/internal/catalog"
)

// baseURL is a var, not a const, so tests can point the client at a local server.
var baseURL = "https://api.themoviedb.org/3"

// SetBaseURLForTest points every client at another host and returns the previous
// value, so a test in another package can reach a stub TMDB. Not for production use.
func SetBaseURLForTest(u string) string {
	old := baseURL
	baseURL = u
	return old
}

// Client is a TMDB API client with rate limiting.
type Client struct {
	http    *http.Client
	limiter *rate.Limiter
	apiKey  string
}

// NewClient creates a TMDB client with 4 req/s rate limit (40/10s official).
func NewClient(apiKey string) *Client {
	return &Client{
		http:    catalog.NewClient(30 * time.Second),
		limiter: rate.NewLimiter(rate.Every(250*time.Millisecond), 1),
		apiKey:  apiKey,
	}
}

// Movie is a minimal movie entry from TMDB discover/search.
type Movie struct {
	ID            int    `json:"id"`
	Title         string `json:"title"`
	OriginalTitle string `json:"original_title"`
	ReleaseDate   string `json:"release_date"`
	Language      string `json:"original_language"`
	PosterPath    string `json:"poster_path"`
	Overview      string `json:"overview"`
}

// DiscoverResponse is the paginated TMDB response.
type DiscoverResponse struct {
	Page    int     `json:"page"`
	Results []Movie `json:"results"`
}

// DiscoverMovies returns movies from TMDB discover endpoint.
func (c *Client) DiscoverMovies(ctx context.Context, lang string, dateGTE, dateLTE string, pages int) ([]Movie, error) {
	var all []Movie
	for page := 1; page <= pages; page++ {
		urlStr := fmt.Sprintf("%s/discover/movie?api_key=%s&primary_release_date.gte=%s&primary_release_date.lte=%s&with_original_language=%s&sort_by=popularity.desc&include_adult=false&include_video=false&page=%d",
			baseURL, c.apiKey, dateGTE, dateLTE, lang, page)

		movies, err := c.fetchDiscoverPage(ctx, urlStr)
		if err != nil {
			return all, err
		}
		all = append(all, movies...)
	}
	return all, nil
}

// DiscoverMoviesByRegion returns movies from a region-specific endpoint (now_playing, popular).
func (c *Client) DiscoverMoviesByRegion(ctx context.Context, endpoint, region string, pages int) ([]Movie, error) {
	var all []Movie
	for page := 1; page <= pages; page++ {
		urlStr := fmt.Sprintf("%s%s?api_key=%s&language=en-US&region=%s&page=%d",
			baseURL, endpoint, c.apiKey, region, page)

		movies, err := c.fetchDiscoverPage(ctx, urlStr)
		if err != nil {
			return all, err
		}
		all = append(all, movies...)
	}
	return all, nil
}

// TrendingMovies returns trending movies for the week.
func (c *Client) TrendingMovies(ctx context.Context, pages int) ([]Movie, error) {
	var all []Movie
	for page := 1; page <= pages; page++ {
		urlStr := fmt.Sprintf("%s/trending/movie/week?api_key=%s&page=%d",
			baseURL, c.apiKey, page)

		movies, err := c.fetchDiscoverPage(ctx, urlStr)
		if err != nil {
			return all, err
		}
		all = append(all, movies...)
	}
	return all, nil
}

// ExternalIDs returns the IMDB ID for a TMDB movie.
func (c *Client) ExternalIDs(ctx context.Context, tmdbID int) (string, error) {
	if err := c.limiter.Wait(ctx); err != nil {
		return "", err
	}

	urlStr := fmt.Sprintf("%s/movie/%d/external_ids?api_key=%s", baseURL, tmdbID, c.apiKey)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return "", err
	}

	resp, err := catalog.Do(ctx, c.http, req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	var result struct {
		IMDBID string `json:"imdb_id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}

	return result.IMDBID, nil
}

// TVExternalIDs returns the IMDB ID for a TMDB TV show.
func (c *Client) TVExternalIDs(ctx context.Context, tmdbID int) (string, error) {
	if err := c.limiter.Wait(ctx); err != nil {
		return "", err
	}

	urlStr := fmt.Sprintf("%s/tv/%d/external_ids?api_key=%s", baseURL, tmdbID, c.apiKey)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return "", err
	}

	resp, err := catalog.Do(ctx, c.http, req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	var result struct {
		IMDBID string `json:"imdb_id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}

	return result.IMDBID, nil
}

// MovieDetails returns full movie details including watch providers.
func (c *Client) MovieDetails(ctx context.Context, tmdbID int) (*MovieDetail, error) {
	if err := c.limiter.Wait(ctx); err != nil {
		return nil, err
	}

	urlStr := fmt.Sprintf("%s/movie/%d?api_key=%s&append_to_response=watch/providers", baseURL, tmdbID, c.apiKey)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return nil, err
	}

	resp, err := catalog.Do(ctx, c.http, req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var detail MovieDetail
	if err := json.NewDecoder(resp.Body).Decode(&detail); err != nil {
		return nil, err
	}

	return &detail, nil
}

// TVDetails returns full TV show details.
func (c *Client) TVDetails(ctx context.Context, tmdbID int) (*TVDetail, error) {
	if err := c.limiter.Wait(ctx); err != nil {
		return nil, err
	}

	urlStr := fmt.Sprintf("%s/tv/%d?api_key=%s&append_to_response=watch/providers", baseURL, tmdbID, c.apiKey)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return nil, err
	}

	resp, err := catalog.Do(ctx, c.http, req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var detail TVDetail
	if err := json.NewDecoder(resp.Body).Decode(&detail); err != nil {
		return nil, err
	}

	return &detail, nil
}

// MovieAlternativeTitles returns the aliases used for movie filename validation.
func (c *Client) MovieAlternativeTitles(ctx context.Context, tmdbID int) ([]string, error) {
	var payload struct {
		Titles []struct {
			Title string `json:"title"`
		} `json:"titles"`
	}
	u := fmt.Sprintf("%s/movie/%d/alternative_titles?api_key=%s", baseURL, tmdbID, url.QueryEscape(c.apiKey))
	if err := c.getJSON(ctx, u, 1<<20, &payload); err != nil {
		return nil, err
	}
	var titles []string
	for _, t := range payload.Titles {
		if t.Title != "" {
			titles = append(titles, t.Title)
		}
	}
	return titles, nil
}

// TVAlternativeTitles returns the titles a show is also released under. Release
// names often use the local title ("L'amica geniale" for "My Brilliant Friend")
// or the source novel ("Wool" for "Silo"), so matching on Name alone rejects
// legitimate torrents.
func (c *Client) TVAlternativeTitles(ctx context.Context, tmdbID int) ([]string, error) {
	if err := c.limiter.Wait(ctx); err != nil {
		return nil, err
	}

	urlStr := fmt.Sprintf("%s/tv/%d/alternative_titles?api_key=%s", baseURL, tmdbID, c.apiKey)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return nil, err
	}

	resp, err := catalog.Do(ctx, c.http, req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var payload struct {
		Results []struct {
			Title string `json:"title"`
		} `json:"results"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, err
	}

	titles := make([]string, 0, len(payload.Results))
	for _, r := range payload.Results {
		if r.Title != "" {
			titles = append(titles, r.Title)
		}
	}
	return titles, nil
}

// DiscoverTV returns TV shows from TMDB discover.
func (c *Client) DiscoverTV(ctx context.Context, lang string, dateGTE, dateLTE string, pages int) ([]TVShow, error) {
	var all []TVShow
	for page := 1; page <= pages; page++ {
		urlStr := fmt.Sprintf("%s/discover/tv?api_key=%s&first_air_date.gte=%s&first_air_date.lte=%s&with_original_language=%s&sort_by=popularity.desc&page=%d",
			baseURL, c.apiKey, dateGTE, dateLTE, lang, page)

		shows, err := c.fetchTVPage(ctx, urlStr)
		if err != nil {
			return all, err
		}
		all = append(all, shows...)
	}
	return all, nil
}

// TVOnTheAir returns TV shows currently on the air.
func (c *Client) TVOnTheAir(ctx context.Context, pages int) ([]TVShow, error) {
	return c.fetchTVListEndpoint(ctx, "/tv/on_the_air", pages)
}

// TVAiringToday returns TV shows airing today.
func (c *Client) TVAiringToday(ctx context.Context, pages int) ([]TVShow, error) {
	return c.fetchTVListEndpoint(ctx, "/tv/airing_today", pages)
}

// TVPopular returns popular TV shows.
func (c *Client) TVPopular(ctx context.Context, pages int) ([]TVShow, error) {
	return c.fetchTVListEndpoint(ctx, "/tv/popular", pages)
}

// TVTrending returns trending TV shows for the week.
func (c *Client) TVTrending(ctx context.Context, pages int) ([]TVShow, error) {
	var all []TVShow
	for page := 1; page <= pages; page++ {
		urlStr := fmt.Sprintf("%s/trending/tv/week?api_key=%s&page=%d",
			baseURL, c.apiKey, page)

		shows, err := c.fetchTVPage(ctx, urlStr)
		if err != nil {
			return all, err
		}
		all = append(all, shows...)
	}
	return all, nil
}

// SearchMovie searches for a movie by query and optional year.
func (c *Client) SearchMovie(ctx context.Context, query, year string) (int, error) {
	if err := c.limiter.Wait(ctx); err != nil {
		return 0, err
	}

	urlStr := fmt.Sprintf("%s/search/movie?api_key=%s&query=%s&page=1",
		baseURL, c.apiKey, url.QueryEscape(query))
	if year != "" {
		urlStr += "&year=" + year
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return 0, err
	}

	resp, err := catalog.Do(ctx, c.http, req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	var result struct {
		Results []struct {
			ID int `json:"id"`
		} `json:"results"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return 0, err
	}

	if len(result.Results) == 0 {
		return 0, fmt.Errorf("no results for %q", query)
	}

	return result.Results[0].ID, nil
}

// SearchMovies returns the first page of matches for a free-text title.
func (c *Client) SearchMovies(ctx context.Context, query, year string) ([]Movie, error) {
	urlStr := fmt.Sprintf("%s/search/movie?api_key=%s&query=%s&page=1",
		baseURL, c.apiKey, url.QueryEscape(query))
	if year != "" {
		urlStr += "&year=" + year
	}
	return c.fetchDiscoverPage(ctx, urlStr)
}

// SearchTV returns the first page of matches for a show name.
func (c *Client) SearchTV(ctx context.Context, query, firstAirYear string) ([]TVShow, error) {
	urlStr := fmt.Sprintf("%s/search/tv?api_key=%s&query=%s&page=1",
		baseURL, c.apiKey, url.QueryEscape(query))
	if firstAirYear != "" {
		urlStr += "&first_air_date_year=" + firstAirYear
	}
	return c.fetchTVPage(ctx, urlStr)
}

// SearchMovieBest returns the best-matching Movie for a free-text title (and optional year),
// using the same response shape as Discover/Popular so callers get title/release_date/language.
func (c *Client) SearchMovieBest(ctx context.Context, query, year string) (Movie, error) {
	movies, err := c.SearchMovies(ctx, query, year)
	if err != nil {
		return Movie{}, err
	}
	if len(movies) == 0 {
		return Movie{}, fmt.Errorf("no results for %q", query)
	}
	return movies[0], nil
}

// SearchTVBest returns the best-matching show for a free-text name, the TV twin of
// SearchMovieBest. Episode stubs written before the show id was persisted carry no
// id at all, so the only way back to TMDB for those is the show's own name.
func (c *Client) SearchTVBest(ctx context.Context, query string, firstAirYear string) (TVShow, error) {
	shows, err := c.SearchTV(ctx, query, firstAirYear)
	if err != nil {
		return TVShow{}, err
	}
	if len(shows) == 0 {
		return TVShow{}, fmt.Errorf("no TV results for %q", query)
	}
	return shows[0], nil
}

// FindTVByIMDB returns the show behind an IMDB id, one request instead of a name
// search plus an external-ids lookup.
func (c *Client) FindTVByIMDB(ctx context.Context, imdbID string) (TVShow, error) {
	if err := c.limiter.Wait(ctx); err != nil {
		return TVShow{}, err
	}
	urlStr := fmt.Sprintf("%s/find/%s?api_key=%s&external_source=imdb_id",
		baseURL, url.PathEscape(imdbID), c.apiKey)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return TVShow{}, err
	}
	resp, err := catalog.Do(ctx, c.http, req)
	if err != nil {
		return TVShow{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return TVShow{}, fmt.Errorf("TMDB answered %d", resp.StatusCode)
	}
	var result struct {
		TVResults []TVShow `json:"tv_results"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return TVShow{}, err
	}
	if len(result.TVResults) == 0 {
		return TVShow{}, fmt.Errorf("no TV show for %s", imdbID)
	}
	return result.TVResults[0], nil
}

// FindByIMDB returns the movies and shows TMDB files under this IMDb id.
func (c *Client) FindByIMDB(ctx context.Context, imdbID string) ([]Movie, []TVShow, error) {
	var result struct {
		Movies []Movie  `json:"movie_results"`
		Shows  []TVShow `json:"tv_results"`
	}
	urlStr := fmt.Sprintf("%s/find/%s?api_key=%s&external_source=imdb_id", baseURL, url.PathEscape(imdbID), c.apiKey)
	if err := c.getJSON(ctx, urlStr, 1<<20, &result); err != nil {
		return nil, nil, err
	}
	return result.Movies, result.Shows, nil
}

func (c *Client) fetchDiscoverPage(ctx context.Context, urlStr string) ([]Movie, error) {
	if err := c.limiter.Wait(ctx); err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return nil, err
	}

	resp, err := catalog.Do(ctx, c.http, req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var result DiscoverResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}

	return result.Results, nil
}

func (c *Client) fetchTVPage(ctx context.Context, urlStr string) ([]TVShow, error) {
	if err := c.limiter.Wait(ctx); err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return nil, err
	}

	resp, err := catalog.Do(ctx, c.http, req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	// catalog.Do only retries 5xx, so a 401 or a 429 arrives here with an error body
	// that decodes to zero results. Reported as "no show", the reaper would read a
	// rate limit as a title that does not exist.
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("TMDB answered %d", resp.StatusCode)
	}

	var result struct {
		Results []TVShow `json:"results"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}

	return result.Results, nil
}

func (c *Client) fetchTVListEndpoint(ctx context.Context, endpoint string, pages int) ([]TVShow, error) {
	var all []TVShow
	for page := 1; page <= pages; page++ {
		urlStr := fmt.Sprintf("%s%s?api_key=%s&page=%d", baseURL, endpoint, c.apiKey, page)

		shows, err := c.fetchTVPage(ctx, urlStr)
		if err != nil {
			return all, err
		}
		all = append(all, shows...)
	}
	return all, nil
}

// MovieDetail is the full movie details response from TMDB.
type MovieDetail struct {
	ID             int                    `json:"id"`
	Title          string                 `json:"title"`
	ReleaseDate    string                 `json:"release_date"`
	Runtime        int                    `json:"runtime"`
	WatchProviders map[string]interface{} `json:"watch/providers"`
}

// TVShow is a minimal TV show entry from TMDB.
type TVShow struct {
	ID           int    `json:"id"`
	Name         string `json:"name"`
	OriginalName string `json:"original_name"`
	FirstAirDate string `json:"first_air_date"`
	Language     string `json:"original_language"`
	GenreIDs     []int  `json:"genre_ids"`
	PosterPath   string `json:"poster_path"`
	Overview     string `json:"overview"`
}

// TVDetail is the full TV show details response from TMDB.
type TVDetail struct {
	ID               int          `json:"id"`
	Name             string       `json:"name"`
	OriginalName     string       `json:"original_name"`
	FirstAirDate     string       `json:"first_air_date"`
	LastAirDate      string       `json:"last_air_date"`
	NextEpisodeToAir *NextEpisode `json:"next_episode_to_air"`
	EpisodeRunTime   []int        `json:"episode_run_time"`
	LastEpisodeToAir *struct {
		Runtime int `json:"runtime"`
	} `json:"last_episode_to_air"`
	NumberOfSeasons int         `json:"number_of_seasons"`
	Seasons         []Season    `json:"seasons"`
	WatchProviders  interface{} `json:"watch/providers"`
}

// NextEpisode is TMDB's next_episode_to_air: the first episode of the show that
// has not aired yet. Everything before it in that season has aired.
type NextEpisode struct {
	SeasonNumber  int    `json:"season_number"`
	EpisodeNumber int    `json:"episode_number"`
	AirDate       string `json:"air_date"`
}

// TVLocalizedNames returns the show's name in each of the given TMDB language tags.
// A release often uses the localized title ("Operazione speciale: Lioness"), which
// alternative_titles does not always carry. Duplicates and blanks are dropped.
func (c *Client) TVLocalizedNames(ctx context.Context, tmdbID int, languages []string) []string {
	var names []string
	seen := make(map[string]bool)
	for _, lang := range languages {
		if err := c.limiter.Wait(ctx); err != nil {
			return names
		}
		urlStr := fmt.Sprintf("%s/tv/%d?api_key=%s&language=%s", baseURL, tmdbID, c.apiKey, url.QueryEscape(lang))
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
		if err != nil {
			continue
		}
		resp, err := catalog.Do(ctx, c.http, req)
		if err != nil {
			continue
		}
		var payload struct {
			Name string `json:"name"`
		}
		err = json.NewDecoder(resp.Body).Decode(&payload)
		resp.Body.Close()
		if err != nil || payload.Name == "" || seen[payload.Name] {
			continue
		}
		seen[payload.Name] = true
		names = append(names, payload.Name)
	}
	return names
}

// SeasonEpisode is one episode of a season as TMDB lists it.
type SeasonEpisode struct {
	EpisodeNumber int    `json:"episode_number"`
	AirDate       string `json:"air_date"`
}

// TVSeasonEpisodes returns the episodes TMDB lists for a season, aired or not.
func (c *Client) TVSeasonEpisodes(ctx context.Context, tmdbID, season int) ([]SeasonEpisode, error) {
	var payload struct {
		Episodes []SeasonEpisode `json:"episodes"`
	}
	u := fmt.Sprintf("%s/tv/%d/season/%d?api_key=%s", baseURL, tmdbID, season, url.QueryEscape(c.apiKey))
	if err := c.getJSON(ctx, u, 4<<20, &payload); err != nil {
		return nil, err
	}
	return payload.Episodes, nil
}

// TVTranslatedNames returns a show's name in every language TMDB has it in.
func (c *Client) TVTranslatedNames(ctx context.Context, tmdbID int) ([]string, error) {
	var payload struct {
		Translations []struct {
			Data struct {
				Name string `json:"name"`
			} `json:"data"`
		} `json:"translations"`
	}
	u := fmt.Sprintf("%s/tv/%d/translations?api_key=%s", baseURL, tmdbID, url.QueryEscape(c.apiKey))
	if err := c.getJSON(ctx, u, 4<<20, &payload); err != nil {
		return nil, err
	}
	var names []string
	for _, t := range payload.Translations {
		if t.Data.Name != "" {
			names = append(names, t.Data.Name)
		}
	}
	return names, nil
}

// Season represents a TV season.
type Season struct {
	SeasonNumber int    `json:"season_number"`
	EpisodeCount int    `json:"episode_count"`
	AirDate      string `json:"air_date"`
}

// HasPremiumProvider checks if a movie/show is available on premium streaming in Italy.
func HasPremiumProvider(providers interface{}) bool {
	if providers == nil {
		return false
	}

	pm, ok := providers.(map[string]interface{})
	if !ok {
		return false
	}

	results, ok := pm["results"].(map[string]interface{})
	if !ok {
		return false
	}

	it, ok := results["IT"].(map[string]interface{})
	if !ok {
		return false
	}

	flatrate, ok := it["flatrate"].([]interface{})
	if !ok {
		return false
	}

	premiumIDs := map[int]bool{8: true, 9: true, 337: true, 531: true}
	for _, p := range flatrate {
		pm, ok := p.(map[string]interface{})
		if !ok {
			continue
		}
		if id, ok := pm["provider_id"].(float64); ok && premiumIDs[int(id)] {
			return true
		}
	}

	return false
}

// ErrNotFound: TMDB has no movie for that IMDb id.
var ErrNotFound = errors.New("not on TMDB")

// FindMovie returns the TMDB id and poster path ("/abc.jpg", "" when it has none) of the movie
// with this IMDb id; ErrNotFound when TMDB does not know it.
func (c *Client) FindMovie(ctx context.Context, imdbID string) (int, string, error) {
	id, poster, _, err := c.FindMovieInfo(ctx, imdbID)
	return id, poster, err
}

// FindMovieInfo is FindMovie with the film's overview (its plot).
func (c *Client) FindMovieInfo(ctx context.Context, imdbID string) (id int, poster, overview string, err error) {
	if err := c.limiter.Wait(ctx); err != nil {
		return 0, "", "", err
	}
	urlStr := fmt.Sprintf("%s/find/%s?api_key=%s&external_source=imdb_id",
		baseURL, url.PathEscape(imdbID), c.apiKey)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return 0, "", "", err
	}
	resp, err := catalog.Do(ctx, c.http, req)
	if err != nil {
		return 0, "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, "", "", fmt.Errorf("TMDB answered %d", resp.StatusCode)
	}
	var result struct {
		MovieResults []struct {
			ID         int    `json:"id"`
			PosterPath string `json:"poster_path"`
			Overview   string `json:"overview"`
		} `json:"movie_results"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&result); err != nil {
		return 0, "", "", err
	}
	if len(result.MovieResults) == 0 {
		return 0, "", "", ErrNotFound
	}
	m := result.MovieResults[0]
	return m.ID, m.PosterPath, m.Overview, nil
}

// Credit is a person TMDB credits on a title, with the id their own page is asked by.
type Credit struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

// castShown is how many of a film's actors the credits keep: the billing order's top.
const castShown = 3

// MovieCredits returns a film's directors and its first billed actors.
func (c *Client) MovieCredits(ctx context.Context, tmdbID int) (directors, cast []Credit, err error) {
	var result struct {
		Cast []struct {
			ID    int    `json:"id"`
			Name  string `json:"name"`
			Order int    `json:"order"`
		} `json:"cast"`
		Crew []struct {
			ID   int    `json:"id"`
			Name string `json:"name"`
			Job  string `json:"job"`
		} `json:"crew"`
	}
	if err := c.getJSON(ctx, fmt.Sprintf("%s/movie/%d/credits?api_key=%s", baseURL, tmdbID, c.apiKey), 4<<20, &result); err != nil {
		return nil, nil, err
	}
	for _, m := range result.Crew {
		if m.Job == "Director" && !slices.Contains(directors, Credit{ID: m.ID, Name: m.Name}) {
			directors = append(directors, Credit{ID: m.ID, Name: m.Name})
		}
	}
	sort.SliceStable(result.Cast, func(a, b int) bool { return result.Cast[a].Order < result.Cast[b].Order })
	for _, m := range result.Cast {
		if len(cast) == castShown {
			break
		}
		cast = append(cast, Credit{ID: m.ID, Name: m.Name})
	}
	return directors, cast, nil
}

// Person is what TMDB knows about someone, for their page.
type Person struct {
	ID           int    `json:"id"`
	Name         string `json:"name"`
	KnownFor     string `json:"known_for_department"`
	Birthday     string `json:"birthday"`
	Deathday     string `json:"deathday"`
	PlaceOfBirth string `json:"place_of_birth"`
	Biography    string `json:"biography"`
	ProfilePath  string `json:"profile_path"`
}

// PersonCredit is one title someone is credited on, as an actor (Character) or crew (Job).
type PersonCredit struct {
	MediaType     string `json:"media_type"` // movie or tv
	ID            int    `json:"id"`
	Title         string `json:"title"` // movie
	OriginalTitle string `json:"original_title"`
	Name          string `json:"name"` // tv
	OriginalName  string `json:"original_name"`
	ReleaseDate   string `json:"release_date"`
	FirstAirDate  string `json:"first_air_date"`
	PosterPath    string `json:"poster_path"`
	Overview      string `json:"overview"`
	GenreIDs      []int  `json:"genre_ids"`
	Character     string `json:"character"`
	Job           string `json:"job"`
	EpisodeCount  int    `json:"episode_count"`
}

// PersonDetails returns someone's details and every title they are credited on (cast first, then crew).
func (c *Client) PersonDetails(ctx context.Context, id int) (*Person, []PersonCredit, error) {
	var p Person
	if err := c.getJSON(ctx, fmt.Sprintf("%s/person/%d?api_key=%s", baseURL, id, c.apiKey), 1<<20, &p); err != nil {
		return nil, nil, err
	}
	var credits struct {
		Cast []PersonCredit `json:"cast"`
		Crew []PersonCredit `json:"crew"`
	}
	if err := c.getJSON(ctx, fmt.Sprintf("%s/person/%d/combined_credits?api_key=%s", baseURL, id, c.apiKey), 8<<20, &credits); err != nil {
		return nil, nil, err
	}
	return &p, append(credits.Cast, credits.Crew...), nil
}

// getJSON fetches one TMDB URL into out, through the client's limiter and retries.
func (c *Client) getJSON(ctx context.Context, urlStr string, limit int64, out any) error {
	if err := c.limiter.Wait(ctx); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return err
	}
	resp, err := catalog.Do(ctx, c.http, req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("TMDB answered %d", resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, limit)).Decode(out)
}

// TVInfo finds a show by name (and first-air year when known): its poster path ("" when it has
// none), its plot, creators and first billed actors. ErrNotFound when TMDB has no such show.
func (c *Client) TVInfo(ctx context.Context, name, year string) (poster, overview string, creators, cast []Credit, err error) {
	u := fmt.Sprintf("%s/search/tv?api_key=%s&query=%s&page=1", baseURL, c.apiKey, url.QueryEscape(name))
	if year != "" {
		u += "&first_air_date_year=" + url.QueryEscape(year)
	}
	var found struct {
		Results []struct {
			ID         int    `json:"id"`
			PosterPath string `json:"poster_path"`
		} `json:"results"`
	}
	if err := c.getJSON(ctx, u, 1<<20, &found); err != nil {
		return "", "", nil, nil, err
	}
	if len(found.Results) == 0 {
		return "", "", nil, nil, ErrNotFound
	}
	overview, creators, cast, err = c.TVPeople(ctx, found.Results[0].ID)
	return found.Results[0].PosterPath, overview, creators, cast, err
}

// TVPeople returns a show's plot, creators and first billed actors (across its seasons), by
// its TMDB id.
func (c *Client) TVPeople(ctx context.Context, tmdbID int) (overview string, creators, cast []Credit, err error) {
	var details struct {
		Overview  string `json:"overview"`
		CreatedBy []struct {
			ID   int    `json:"id"`
			Name string `json:"name"`
		} `json:"created_by"`
		Credits struct {
			Cast []struct {
				ID    int    `json:"id"`
				Name  string `json:"name"`
				Order int    `json:"order"`
			} `json:"cast"`
		} `json:"aggregate_credits"`
	}
	u := fmt.Sprintf("%s/tv/%d?api_key=%s&append_to_response=aggregate_credits", baseURL, tmdbID, c.apiKey)
	if err := c.getJSON(ctx, u, 8<<20, &details); err != nil {
		return "", nil, nil, err
	}
	for _, p := range details.CreatedBy {
		if p.Name != "" && !slices.Contains(creators, Credit{ID: p.ID, Name: p.Name}) {
			creators = append(creators, Credit{ID: p.ID, Name: p.Name})
		}
	}
	sort.SliceStable(details.Credits.Cast, func(a, b int) bool { return details.Credits.Cast[a].Order < details.Credits.Cast[b].Order })
	for _, m := range details.Credits.Cast {
		if len(cast) == castShown {
			break
		}
		if m.Name != "" {
			cast = append(cast, Credit{ID: m.ID, Name: m.Name})
		}
	}
	return details.Overview, creators, cast, nil
}

// RuntimeMinutes is the show's shortest known episode length, 0 when TMDB gives none: the last
// aired episode's runtime and every listed episode_run_time (often empty). The shortest, so a
// long finale does not raise the bar for the regular episodes.
func (d *TVDetail) RuntimeMinutes() int {
	if d == nil {
		return 0
	}
	m := 0
	take := func(r int) {
		if r > 0 && (m == 0 || r < m) {
			m = r
		}
	}
	if d.LastEpisodeToAir != nil {
		take(d.LastEpisodeToAir.Runtime)
	}
	for _, r := range d.EpisodeRunTime {
		take(r)
	}
	return m
}

// Recommendations returns what TMDB recommends after a film ("movie") or a show ("tv"): the
// titles its users watch together, first page, each marked with its media type.
func (c *Client) Recommendations(ctx context.Context, kind string, id int) ([]PersonCredit, error) {
	if kind != "movie" && kind != "tv" {
		return nil, fmt.Errorf("kind must be movie or tv, got %q", kind)
	}
	var out struct {
		Results []PersonCredit `json:"results"`
	}
	if err := c.getJSON(ctx, fmt.Sprintf("%s/%s/%d/recommendations?api_key=%s&page=1", baseURL, kind, id, c.apiKey), 4<<20, &out); err != nil {
		return nil, err
	}
	for i := range out.Results {
		out.Results[i].MediaType = kind
	}
	return out.Results, nil
}
