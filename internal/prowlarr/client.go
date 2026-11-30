package prowlarr

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"tiramisu/internal/catalog"
	"tiramisu/internal/catalog/fetchcache"
	"tiramisu/internal/library"
)

const (
	// searchTimeout bounds the whole parallel search. Measured: 3-7s idle, more under sync
	// load, so the previous 25s turned a busy Prowlarr into "no releases found".
	searchTimeout = 45 * time.Second
	// resolveHashTimeout bounds one 301->magnet lookup through Prowlarr's download proxy.
	resolveHashTimeout = 20 * time.Second
)

// Client queries the Prowlarr API and returns results in Stremio/Torrentio format.
// Thread-safe: all methods are safe for concurrent use.
type Client struct {
	cfg        ConfigProwlarr
	httpClient *http.Client
	searchURL  string

	capsMu     sync.Mutex
	caps       indexerCaps
	capsAt     time.Time
	capsFailAt time.Time

	idTextMu sync.Mutex
	idText   map[int]*idTextStat // per indexer: does the IMDb id as free text find anything
}

// NewClient creates a Prowlarr client from the given configuration.
// Returns nil if Prowlarr is not enabled.
func NewClient(cfg ConfigProwlarr) *Client {
	if !cfg.Enabled {
		return nil
	}
	return &Client{
		cfg: cfg,
		httpClient: &http.Client{
			// Slightly above searchTimeout: the per-call deadline must fire first, or
			// every slow search would be retried up to three times by catalog.Do.
			Timeout: searchTimeout + 5*time.Second,
			Transport: &http.Transport{
				MaxIdleConns:        32,
				MaxIdleConnsPerHost: 32, // one request per indexer and query, in parallel
				IdleConnTimeout:     90 * time.Second,
			},
		},
		searchURL: cfg.URL + "/api/v1/search",
	}
}

// FetchTorrents queries Prowlarr and returns Stremio-format streams.
// contentType is "movie" or "series". title is the show/movie name.
// year is the release year and is only used as a keyword-search qualifier for movies
// (a series' year reflects season 1's air date, not later seasons, so it isn't used there).
// seasons is optional and used for series keyword search (e.g. "title s01").
//
// An error means the search itself did not complete - every query failed or timed out.
// That is not the same as a search that ran and found nothing, and callers must not cache
// it as "no releases exist": a slow Prowlarr would otherwise blacklist the title for a day.
func (c *Client) FetchTorrents(ctx context.Context, imdbID, contentType, title string, year int, seasons ...int) ([]Stream, error) {
	if c == nil {
		return []Stream{}, nil
	}
	return c.FetchTorrentsFiltered(ctx, imdbID, contentType, title, year, nil, seasons...)
}

// FetchTorrentsFiltered is FetchTorrents with a gate applied before the info hashes are
// resolved. Callers that already know which releases they will discard should pass it:
// each resolution is a serialised round trip through Prowlarr, so gating afterwards
// pays for candidates that are thrown away moments later. A nil keep behaves exactly
// like FetchTorrents.
func (c *Client) FetchTorrentsFiltered(ctx context.Context, imdbID, contentType, title string, year int, keep func(Stream) bool, seasons ...int) ([]Stream, error) {
	streams, _, err := c.FetchTorrentsStatus(ctx, imdbID, contentType, title, year, keep, seasons...)
	return streams, err
}

// FetchTorrentsStatus is FetchTorrentsFiltered with the search's own health reported
// back: complete is false when some queries failed while others answered. The streams
// are still usable, but "nothing found" cannot be read as "nothing exists".
func (c *Client) FetchTorrentsStatus(ctx context.Context, imdbID, contentType, title string, year int, keep func(Stream) bool, seasons ...int) ([]Stream, bool, error) {
	return c.fetchStatus(ctx, imdbID, contentType, title, year, keep, true, seasons...)
}

// FetchCandidates is FetchTorrentsStatus without resolving any hash: a release the
// indexer listed without one comes back with an empty InfoHash and its DownloadURL,
// and the caller resolves it only if it picks it (FetchTorrent). Resolving is a round
// trip per release, so resolving them all paid for every candidate to use one.
func (c *Client) FetchCandidates(ctx context.Context, imdbID, contentType, title string, year int, keep func(Stream) bool, seasons ...int) ([]Stream, bool, error) {
	return c.fetchStatus(ctx, imdbID, contentType, title, year, keep, false, seasons...)
}

func (c *Client) fetchStatus(ctx context.Context, imdbID, contentType, title string, year int, keep func(Stream) bool, resolve bool, seasons ...int) ([]Stream, bool, error) {
	if c == nil {
		return []Stream{}, true, nil
	}
	key := fmt.Sprint("prowlarr\x00", imdbID, "\x00", contentType, "\x00", title, "\x00", year, "\x00", seasons)
	// Two Library searches of one title (the profile's and the kept-out releases) share one query.
	results, whole, err := fetchcache.Do(ctx, key, func() ([]ProwlarrResult, bool, error) {
		r, p, err := c.fetchFromProwlarrStatus(ctx, imdbID, contentType, title, year, seasons...)
		return r, !p, err
	})
	if err != nil {
		return []Stream{}, false, err
	}
	partial := !whole
	results = slices.Clone(results) // the cached slice is shared
	streams, unresolved := c.mapStreams(ctx, results, keep, resolve)
	// A release whose hash never resolved was dropped in silence, and a search that
	// produced nothing BECAUSE of that is an indexer or proxy failure, not proof the
	// title is dead: the caller must not condemn a stub on it. One unresolvable result
	// among usable ones is not enough to invalidate the search, though - an indexer
	// that never resolves would otherwise switch the reaper off for good.
	complete := !partial && (len(streams) > 0 || unresolved == 0)
	return streams, complete, nil
}

// fetchFromProwlarrStatus executes an API query using the IMDb ID and merges results by
// infoHash. For a series with seasons it also runs keyword searches ("Show Name s01") in
// parallel; for a movie it adds a single "Title Year" query, since indexers without
// IMDb-ID search (1337x and friends) otherwise never contribute movie results at all.
// partial=true means at least one query failed while another answered: the merged
// results are usable, but incomplete.
func (c *Client) fetchFromProwlarrStatus(ctx context.Context, imdbID, contentType, title string, year int, seasons ...int) ([]ProwlarrResult, bool, error) {
	prowlarrType := "movie"
	if contentType == "series" {
		prowlarrType = "tvsearch"
	}

	baseParams := map[string]string{
		"apikey":     c.cfg.APIKey,
		"type":       prowlarrType,
		"indexerIds": "-2",
		"limit":      "100", // V1.7.4: Explicit limit to cover more releases in season searches
	}

	type result struct {
		items []ProwlarrResult
		idx   int
		err   error
	}

	ctx, cancel := context.WithTimeout(ctx, searchTimeout)
	defer cancel()

	// The IMDb id goes as a structured search to the indexers that declare one (Torznab
	// trackers often do), and as free text to the rest: there it only matches releases
	// that print the id, and to an id-capable indexer free text is a slow, blind query.
	caps := c.capabilities(ctx)
	idIndexers, textIndexers := caps.movieIMDb, caps.movieText
	if contentType == "series" {
		idIndexers, textIndexers = caps.tvIMDb, caps.tvText
	}

	var queries []map[string]string
	if len(idIndexers) > 0 && imdbID != "" {
		ids := map[string]string{"indexerIds": indexerList(idIndexers)}
		if contentType == "series" && len(seasons) > 0 {
			for _, s := range seasons {
				queries = append(queries, mergeParams(baseParams, mergeParams(ids, map[string]string{
					"query": fmt.Sprintf("{ImdbId:%s}{Season:%d}", imdbID, s),
				})))
			}
		} else {
			queries = append(queries, mergeParams(baseParams, mergeParams(ids, map[string]string{
				"query": fmt.Sprintf("{ImdbId:%s}", imdbID),
			})))
		}
	}
	switch textID := c.idTextTargets(textIndexers); {
	case len(idIndexers) == 0 && len(textIndexers) == 0:
		// Capabilities unknown: every indexer, as free text, as Prowlarr fans it out.
		queries = append(queries, mergeParams(baseParams, map[string]string{
			"query": imdbID,
		}))
	case len(textID) > 0 && imdbID != "":
		queries = append(queries, mergeParams(baseParams, map[string]string{
			"query": imdbID, "indexerIds": indexerList(textID),
		}))
	}
	if len(queries) == 0 && len(textIndexers) > 0 {
		// Every indexer was dropped from the id and there is no title query: the id as
		// text is still a search, and some request must run.
		queries = append(queries, mergeParams(baseParams, map[string]string{
			"query": imdbID, "indexerIds": indexerList(textIndexers),
		}))
	}
	if len(queries) == 0 {
		return nil, false, nil // no id and no title: nothing to ask, nothing found
	}
	imdbQueries := len(queries)

	// Secondary queries: Title + Season keywords (Series only)
	if contentType == "series" && len(seasons) > 0 {
		// Clean title for keyword search (remove colons)
		cleanTitle := strings.ReplaceAll(title, ":", "")
		for _, s := range seasons {
			queries = append(queries, mergeParams(baseParams, map[string]string{
				"query": fmt.Sprintf("%s s%02d", cleanTitle, s),
			}))
		}
	}

	// Secondary query: Title + Year keyword (Movies only) — narrows matches on indexers
	// that do free-text search, and gives indexers without IMDb-ID search (1337x, etc.)
	// a chance to return anything at all.
	if contentType == "movie" && year > 0 {
		cleanTitle := strings.ReplaceAll(title, ":", "")
		queries = append(queries, mergeParams(baseParams, map[string]string{
			"query": fmt.Sprintf("%s %d", cleanTitle, year),
		}))
	}

	// One request per indexer: Prowlarr answers a multi-indexer search only when its
	// slowest indexer has, so one indexer stuck on a challenge used to fail them all.
	// Failures are judged per original query, as when each went to Prowlarr once with
	// "-2": the IMDb requests (id and free text) are one query, each title query another.
	queries, origin := splitPerIndexer(queries, append(append([]int(nil), idIndexers...), textIndexers...))
	group := make([]int, len(origin))
	logical := 0
	for i, o := range origin {
		group[i] = max(0, o-imdbQueries+min(imdbQueries, 1))
		logical = max(logical, group[i]+1)
	}

	// All in parallel: a shared cap would fill with the stalled indexer's requests and
	// starve the others. The indexers get the searches they got from Prowlarr's fan-out.
	ch := make(chan result, len(queries))
	for i, params := range queries {
		go func() {
			items, err := c.queryCtx(ctx, params)
			ch <- result{items: items, idx: i, err: err}
		}()
	}

	// Collect results preserving q1-first order for dedup
	collected := make([][]ProwlarrResult, len(queries))
	failed := make([]bool, len(queries))
	answered := make([]bool, logical)
	var lastErr error
	for range queries {
		r := <-ch
		collected[r.idx] = r.items
		if r.err != nil {
			lastErr = r.err
			failed[r.idx] = true
		} else {
			answered[group[r.idx]] = true
		}
	}
	if imdbQueries > 0 && len(textIndexers)+len(idIndexers) > 0 {
		c.recordIDText(imdbID, queries, group, collected, failed)
	}
	// A query fails only when none of its indexers answered, as when Prowlarr fanned it
	// out and skipped the failing ones: one indexer that is always down must not make
	// every search partial and keep the reaper off for good. A total failure is an
	// error; a partial one still returns its results, but the caller is told the search
	// was incomplete so "nothing found" is not mistaken for "nothing exists".
	failures := 0
	for _, ok := range answered {
		if !ok {
			failures++
		}
	}
	if failures == logical {
		return nil, false, fmt.Errorf("all %d Prowlarr queries failed: %w", failures, lastErr)
	}

	// Merge deduplicating by infoHash when available, or by guid for no-hash results.
	// No-hash results with a downloadUrl are kept for later hash resolution.
	var all []ProwlarrResult
	for _, items := range collected {
		all = append(all, items...)
	}
	seen := make(map[string]bool, len(all))
	merged := make([]ProwlarrResult, 0, len(all))
	for _, r := range all {
		// A malformed hash is treated as missing; some indexers give only the magnet.
		r.InfoHash = HexHash(r.InfoHash)
		if r.InfoHash == "" {
			r.InfoHash = HexHash(library.HashFromMagnet(r.MagnetUrl))
		}
		var key string
		if r.InfoHash != "" {
			key = strings.ToLower(r.InfoHash)
		} else if r.DownloadUrl != "" {
			key = r.Guid
		} else {
			continue
		}
		if !seen[key] {
			seen[key] = true
			merged = append(merged, r)
		}
	}
	return merged, failures > 0, nil
}

// SearchOptions narrows one free-text search.
type SearchOptions struct {
	Categories []int
	IndexerIDs []int
}

// SearchWithOptions runs one free-text query with the given narrowing. The whole
// call is bounded by searchTimeout, so a stalled indexer cannot hold a caller for
// the retries catalog.Do would otherwise stack on top of it.
func (c *Client) SearchWithOptions(ctx context.Context, query string, opts SearchOptions) ([]ProwlarrResult, error) {
	if c == nil {
		return nil, fmt.Errorf("prowlarr: client is disabled")
	}
	ctx, cancel := context.WithTimeout(ctx, searchTimeout)
	defer cancel()

	params := map[string]string{
		"apikey": c.cfg.APIKey,
		"type":   "search",
		"query":  query,
		"limit":  "100",
	}
	if len(opts.Categories) > 0 {
		params["categories"] = joinInts(opts.Categories)
	}
	if len(opts.IndexerIDs) > 0 {
		params["indexerIds"] = joinInts(opts.IndexerIDs)
	}
	return c.queryCtx(ctx, params)
}

// Search runs one free-text query and returns the raw results. It is the generic
// entry point for callers whose query is not an IMDb id, such as the music importer.
// categories, when non-empty, restricts the search to those indexer category ids.
func (c *Client) Search(ctx context.Context, query string, categories ...int) ([]ProwlarrResult, error) {
	return c.SearchWithOptions(ctx, query, SearchOptions{Categories: categories})
}

func joinInts(values []int) string {
	parts := make([]string, 0, len(values))
	for _, value := range values {
		parts = append(parts, strconv.Itoa(value))
	}
	return strings.Join(parts, ",")
}

// ResolveHash follows a result's download link to its magnet and returns the info
// hash. Indexers like RuTracker expose no hash in the search response, only this
// link, so callers that gate on the hash resolve it here.
func (c *Client) ResolveHash(ctx context.Context, downloadURL string) string {
	if c == nil || strings.TrimSpace(downloadURL) == "" {
		return ""
	}
	return c.resolveHashFromDownloadURL(ctx, downloadURL)
}

// maxTorrentBytes bounds a .torrent download: real ones are a few hundred KB.
const maxTorrentBytes = 8 << 20

// FetchTorrent fetches the release a download link points to: a .torrent (an indexer
// logged in with the user's account serves one, with their passkey tracker and the
// metadata) or a redirect to a magnet (its trackers). Called for the release a sync
// picks, never for every result.
func (c *Client) FetchTorrent(ctx context.Context, downloadURL string) (library.TorrentSource, error) {
	if c == nil || strings.TrimSpace(downloadURL) == "" {
		return library.TorrentSource{}, fmt.Errorf("no download link")
	}
	ctx, cancel := context.WithTimeout(ctx, resolveHashTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", downloadURL, nil)
	if err != nil {
		return library.TorrentSource{}, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36")
	noRedirect := &http.Client{
		Timeout:       resolveHashTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := noRedirect.Do(req)
	if err != nil {
		return library.TorrentSource{}, fmt.Errorf("fetch release: %s", library.RedactSecrets(err.Error()))
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusMovedPermanently || resp.StatusCode == http.StatusFound:
		return library.ParseMagnetSource(resp.Header.Get("Location"))
	case resp.StatusCode == http.StatusOK:
		data, err := io.ReadAll(io.LimitReader(resp.Body, maxTorrentBytes+1))
		if err != nil {
			return library.TorrentSource{}, err
		}
		if len(data) > maxTorrentBytes {
			return library.TorrentSource{}, fmt.Errorf("release file larger than %d bytes", maxTorrentBytes)
		}
		return library.ParseTorrentFile(data)
	default:
		return library.TorrentSource{}, fmt.Errorf("fetch release: status %d", resp.StatusCode)
	}
}

// queryCtx runs one Prowlarr search and returns the raw results.
func (c *Client) queryCtx(ctx context.Context, params map[string]string) ([]ProwlarrResult, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", c.searchURL, nil)
	if err != nil {
		log.Printf("[Prowlarr] Error building request: %v", err)
		return nil, err
	}

	q := req.URL.Query()
	for k, v := range params {
		q.Set(k, v)
	}
	req.URL.RawQuery = q.Encode()

	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36")
	req.Header.Set("Accept", "application/json")

	// catalog.Do adds retry (network errors/5xx) with exponential backoff, bounded by ctx's deadline.
	resp, err := catalog.Do(ctx, c.httpClient, req)
	if err != nil {
		log.Printf("[Prowlarr] Error fetching from API (indexers %s, query %q): %v", params["indexerIds"], params["query"], err)
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		log.Printf("[Prowlarr] API returned status %d", resp.StatusCode)
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}

	var results []ProwlarrResult
	if err := json.NewDecoder(resp.Body).Decode(&results); err != nil {
		log.Printf("[Prowlarr] Error decoding response: %v", err)
		return nil, err
	}
	return results, nil
}

// mapToStremioFormat converts raw Prowlarr results to Stremio/Torrentio stream format.
// Results without infoHash but with a downloadUrl have their hash resolved via a
// lightweight GET request that follows Prowlarr's 301→magnet redirect.
// Resolution is performed concurrently (up to 5 goroutines).
func (c *Client) mapToStremioFormat(results []ProwlarrResult) []Stream {
	streams, _ := c.mapToStremioFiltered(context.Background(), results, nil)
	return streams
}

// toStream builds the Stream a result maps to. Everything except InfoHash is known
// before resolution, which is what lets a caller gate on it first.
func (c *Client) toStream(res ProwlarrResult) Stream {
	resTag := resolveResolution(res.Quality.Quality.Resolution, res.Title)
	sizeGB := float64(res.Size) / (1024 * 1024 * 1024)
	return Stream{
		Name: fmt.Sprintf("Torrentio\n%s", resTag),
		Title: fmt.Sprintf("%s\n👤 %d ⬇️ %d\n💾 %.2fGB",
			res.Title, res.Seeders, res.Leechers, sizeGB),
		InfoHash:      res.InfoHash,
		SizeGB:        sizeGB,
		DownloadURL:   res.DownloadUrl,
		BehaviorHints: BehaviorHints{BingeGroup: fmt.Sprintf("prowlarr-%s", resTag)},
	}
}

// mapToStremioFiltered is mapToStremioFormat with an optional gate applied BEFORE the
// hashes are resolved. Resolution is a serialised round trip through Prowlarr (the
// proxy handles one at a time), so resolving a release the caller will discard a
// moment later is the dominant cost of a search: on a real query 68 of 78 results
// were rejected by the engine's own gates after being resolved.
//
// keep receives the Stream as it will be returned, with InfoHash still empty for the
// ones that need resolving. A nil keep resolves everything, which is the old behaviour.
// It also returns how many kept results had to be dropped because their hash could not
// be resolved, so the caller can tell an empty answer from a degraded one.
func (c *Client) mapToStremioFiltered(ctx context.Context, results []ProwlarrResult, keep func(Stream) bool) ([]Stream, int) {
	return c.mapStreams(ctx, results, keep, true)
}

// mapStreams is mapToStremioFiltered; with resolve false the releases without a hash
// are returned as they are, with their DownloadURL, instead of being resolved.
func (c *Client) mapStreams(ctx context.Context, results []ProwlarrResult, keep func(Stream) bool, resolve bool) ([]Stream, int) {
	if len(results) == 0 {
		return []Stream{}, 0
	}

	// V1.7.3: Sort by size descending immediately. This ensures that high-quality
	// 4K releases (usually the largest) are at the top and get their infoHashes
	// resolved first if missing.
	sort.Slice(results, func(i, j int) bool {
		return results[i].Size > results[j].Size
	})

	// Separate results: those with hash are ready, those without need resolution.
	type indexed struct {
		idx int
		res ProwlarrResult
	}
	ready := make([]ProwlarrResult, 0, len(results))
	needsResolution := make([]indexed, 0)

	for i, res := range results {
		if garbageRe.MatchString(res.Title) {
			continue
		}
		if keep != nil && !keep(c.toStream(res)) {
			continue
		}
		if res.InfoHash != "" || (!resolve && res.DownloadUrl != "") {
			ready = append(ready, res)
		} else if res.DownloadUrl != "" {
			needsResolution = append(needsResolution, indexed{i, res})
		}
	}

	// Resolve missing hashes concurrently (max 5 workers). Never cap this list: the size sort
	// only sets priority, and truncating it would drop the smaller 1080p releases that a
	// 1080p-preferring quality preset exists to select.
	unresolved := 0
	if len(needsResolution) > 0 {
		sem := make(chan struct{}, 5)
		var mu sync.Mutex
		var wg sync.WaitGroup
		for _, item := range needsResolution {
			wg.Add(1)
			item := item
			go func() {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				hash := c.resolveHashFromDownloadURL(ctx, item.res.DownloadUrl)
				mu.Lock()
				if hash != "" {
					item.res.InfoHash = hash
					ready = append(ready, item.res)
				} else {
					unresolved++
				}
				mu.Unlock()
			}()
		}
		wg.Wait()
	}

	streams := make([]Stream, 0, len(ready))
	for _, res := range ready {
		streams = append(streams, c.toStream(res))
	}
	if unresolved > 0 {
		log.Printf("[Prowlarr] %d result(s) dropped: hash could not be resolved", unresolved)
	}
	return streams, unresolved
}

// resolveHashFromDownloadURL fetches what the Prowlarr download link serves and returns
// the uppercase hex infohash, or "" on failure. A public indexer answers with a redirect
// to a magnet; a logged-in one (Torznab, private trackers) with the .torrent itself,
// whose hash is computed in memory.
//
// The budget is 20s because Prowlarr proxies this to the indexer: measured 1.8s/13s/>20s
// on three 1337x URLs. Indexers that return an infoHash inline never reach this path, so
// a short budget silently dropped only the results that need it most.
func (c *Client) resolveHashFromDownloadURL(ctx context.Context, downloadURL string) string {
	src, err := c.FetchTorrent(ctx, downloadURL)
	if err != nil {
		return ""
	}
	return strings.ToUpper(HexHash(src.Hash))
}

// HexHash returns h if it is a v1 info hash in hex, "" otherwise: a magnet can carry
// the base32 form, which nothing downstream reads.
func HexHash(h string) string {
	if !reHexHash.MatchString(h) {
		return ""
	}
	return h
}

// resolveResolution determines the resolution tag from the API value or falls back to regex.
func resolveResolution(resVal int, title string) string {
	switch resVal {
	case 2160:
		return "4k"
	case 1080:
		return "1080p"
	case 720:
		return "720p"
	}

	// Fallback: regex on title
	if res4kRe.MatchString(title) {
		return "4k"
	}
	if res1080Re.MatchString(title) {
		return "1080p"
	}
	if res720Re.MatchString(title) {
		return "720p"
	}
	return ""
}

// splitPerIndexer turns each query into one request per target indexer: "-2" means every
// indexer in all, a list means its own ids. origin[i] is the query request i came from.
// With all empty (indexers unknown) the queries are returned unchanged and Prowlarr fans
// them out itself.
func splitPerIndexer(queries []map[string]string, all []int) (out []map[string]string, origin []int) {
	if len(all) == 0 {
		origin = make([]int, len(queries))
		for i := range origin {
			origin[i] = i
		}
		return queries, origin
	}
	for qi, q := range queries {
		targets := all
		if ids := q["indexerIds"]; ids != "-2" {
			targets = nil
			for _, f := range strings.Split(ids, ",") {
				if id, err := strconv.Atoi(strings.TrimSpace(f)); err == nil {
					targets = append(targets, id)
				}
			}
		}
		for _, id := range targets {
			out = append(out, mergeParams(q, map[string]string{"indexerIds": strconv.Itoa(id)}))
			origin = append(origin, qi)
		}
	}
	return out, origin
}

// mergeParams combines two parameter maps. Second map overrides first on conflicts.
func mergeParams(base, extra map[string]string) map[string]string {
	result := make(map[string]string, len(base)+len(extra))
	for k, v := range base {
		result[k] = v
	}
	for k, v := range extra {
		result[k] = v
	}
	return result
}
