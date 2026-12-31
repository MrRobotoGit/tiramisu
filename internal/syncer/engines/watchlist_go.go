package engines

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/time/rate"

	"tiramisu/internal/catalog"
	"tiramisu/internal/catalog/mediaserver"
	"tiramisu/internal/catalog/tmdb"
	"tiramisu/internal/catalog/torrentio"
	"tiramisu/internal/config"
	"tiramisu/internal/library"
	"tiramisu/internal/metadb"
	"tiramisu/internal/prowlarr"
)

// WatchlistGoEngine is the pure Go implementation of watchlist sync.
type WatchlistGoEngine struct {
	movieReleaseTitleCheck  string
	movieRequireHomeRelease bool
	movieFilenameCheck      string

	gostorm    *GoStormClient
	tmdb       *tmdb.Client
	torrentio  *torrentio.Client
	prowlarr   *prowlarr.Client
	mediasrv   mediaserver.Client
	changes    mediaserver.Changes
	httpClient *http.Client
	moviesDir  string
	plexURL    string
	plexToken  string
	sectionID  int
	limiter    *rate.Limiter
	logger     *log.Logger
	db         *metadb.DB
	audioReg   library.AudioRegistry
	release    ReleaseFunc
	// blacklistStore is nil without a DB: a nil *metadb.DB must not become a non-nil interface.
	blacklistStore BlacklistStore

	weights       config.MovieWeights
	preferredLang *regexp.Regexp
}

// WatchlistConfig holds all config needed for the engine.
type WatchlistConfig struct {
	MovieReleaseTitleCheck  string
	MovieRequireHomeRelease bool
	MovieFilenameCheck      string

	// DB is the state DB the audio ownership guard consults before dropping a
	// torrent. Optional: nil means no audio is configured.
	DB              *metadb.DB
	AudioRegistry   library.AudioRegistry
	Release         ReleaseFunc
	GoStormURL      string
	Torrents        Backend // the engine (stub URLs still use GoStormURL)
	TMDBAPIKey      string
	TorrentioURL    string
	PlexURL         string
	PlexToken       string
	PlexSection     int
	MoviesDir       string
	MediaServerType string
	LogsDir         string
	ProwlarrCfg     prowlarr.ConfigProwlarr
	Weights         config.MovieWeights
	Language        config.LanguageConfig
}

// NewWatchlistGoEngine creates a new Go watchlist sync engine.
func NewWatchlistGoEngine(cfg WatchlistConfig) *WatchlistGoEngine {
	var prowlarrClient *prowlarr.Client
	if cfg.ProwlarrCfg.Enabled {
		prowlarrClient = prowlarr.NewClient(cfg.ProwlarrCfg)
	}

	logPath := filepath.Join(cfg.LogsDir, "watchlist-sync.log")
	logFile, _ := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	logger := log.New(io.MultiWriter(os.Stdout, logFile), "[WatchlistSync] ", log.LstdFlags)

	e := &WatchlistGoEngine{
		movieReleaseTitleCheck:  cfg.MovieReleaseTitleCheck,
		movieRequireHomeRelease: cfg.MovieRequireHomeRelease,
		movieFilenameCheck:      cfg.MovieFilenameCheck,

		gostorm:    NewGoStormClient(cfg.Torrents, cfg.GoStormURL),
		tmdb:       tmdb.NewClient(cfg.TMDBAPIKey),
		torrentio:  torrentio.NewClient(cfg.TorrentioURL, "sort=qualitysize|qualityfilter=480p,720p,scr,cam"),
		prowlarr:   prowlarrClient,
		mediasrv:   mediaserver.New(cfg.MediaServerType, cfg.PlexURL, cfg.PlexToken),
		httpClient: catalog.NewClient(20 * time.Second),
		moviesDir:  cfg.MoviesDir,
		plexURL:    cfg.PlexURL,
		plexToken:  cfg.PlexToken,
		sectionID:  cfg.PlexSection,
		limiter:    rate.NewLimiter(rate.Every(500*time.Millisecond), 1),
		logger:     logger,
		db:         cfg.DB,
		audioReg:   cfg.AudioRegistry,
		release:    cfg.Release,

		weights:       cfg.Weights,
		preferredLang: CompileLanguageRegex(cfg.Language.PreferredTerms, cfg.Language.PreferredFlags),
	}
	if cfg.DB != nil {
		e.blacklistStore = cfg.DB
	}
	return e
}

func (e *WatchlistGoEngine) Name() string { return "watchlist" }

func (e *WatchlistGoEngine) Run(ctx context.Context) error {
	e.logger.Printf("[WatchlistSync] Starting sync")
	added := 0
	// Deferred for the changes a stopped run left; a run stopped now leaves its own to the next.
	defer func() {
		if ctx.Err() != nil {
			return
		}
		if err := e.changes.Refresh(ctx, e.mediasrv, e.sectionID, added > 0, e.logger.Printf); err != nil {
			e.logger.Printf("[WatchlistSync] media server refresh failed: %v", err)
		}
	}()
	items, err := e.fetchWatchlist(ctx)
	if err != nil {
		e.logger.Printf("[WatchlistSync] Failed to fetch watchlist: %v", err)
		return fmt.Errorf("fetch watchlist: %w", err)
	}
	e.logger.Printf("[WatchlistSync] Watchlist items: %d", len(items))
	if len(items) == 0 {
		return nil
	}

	// Read every run: a release removed from the library is blacklisted, and the watchlist
	// must not put it back.
	blacklist, ok := readBlacklist(e.blacklistStore, e.logger)
	if !ok {
		return fmt.Errorf("cannot read the blacklist: no release added")
	}

	imdbSet, titleIndex := e.buildExistingIndex(ctx)

	skipped := 0

	for _, item := range items {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		if item.Type != "movie" {
			continue
		}

		if item.IMDBID == "" {
			item.IMDBID, err = e.resolveIMDB(ctx, item.Title, item.Year)
			if err != nil || item.IMDBID == "" {
				skipped++
				continue
			}
		}

		if e.isAlreadyPresent(item, imdbSet, titleIndex) {
			continue
		}
		if blacklist.blocksMovieTitle(item.Title) {
			e.logger.Printf("[WatchlistSync] %s: title blacklisted, skipped", item.Title)
			skipped++
			continue
		}

		if !movieHomeReleaseAllowed(ctx, e.movieRequireHomeRelease, item.IMDBID, e.tmdb, e.logger) {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			skipped++
			continue
		}

		year, _ := strconv.Atoi(item.Year)
		streams, err := e.getStreams(ctx, item.IMDBID, item.Title, year)
		if err != nil || len(streams) == 0 {
			skipped++
			continue
		}

		candidates := e.pickBestStream(withoutBlacklisted(streams, blacklist))
		if len(candidates) == 0 {
			skipped++
			continue
		}

		filenameCheck := movieFilenameValidator{mode: e.movieFilenameCheck, imdb: item.IMDBID, client: e.tmdb, logger: e.logger}
		mkvCreated := false
		tried := make(map[string]bool, len(candidates))
		for _, candidate := range candidates {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			infoHash, src, ok := fetchRelease(ctx, e.prowlarr, candidate.InfoHash, item.Title, candidate.DownloadURL, e.logger.Printf)
			if !ok || tried[infoHash] {
				continue
			}
			tried[infoHash] = true
			// The hash may only be known once the release file is fetched.
			if blacklist.blocksHash(infoHash) {
				continue
			}

			allowedRelease := filenameCheck.allowsRelease(ctx, e.movieReleaseTitleCheck, candidate.Title, infoHash)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !allowedRelease {
				continue
			}

			magnet := releaseMagnetFrom(ctx, e.gostorm, infoHash, item.Title, src, e.logger.Printf)
			hash, err := e.gostorm.AddTorrent(ctx, magnet, item.Title)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil || hash == "" {
				continue
			}

			torrentInfo, err := e.gostorm.GetTorrentInfo(ctx, hash, 25)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				_, _ = e.dropTorrent(ctx, hash)
				continue
			}

			isBDMV := false
			for _, f := range torrentInfo.FileStats {
				if strings.Contains(strings.ToUpper(f.Path), "BDMV") {
					isBDMV = true
					break
				}
			}
			if isBDMV {
				_, _ = e.dropTorrent(ctx, hash)
				continue
			}

			var bestFile *FileStat
			for i := range torrentInfo.FileStats {
				f := &torrentInfo.FileStats[i]
				if strings.HasSuffix(strings.ToLower(f.Path), ".mkv") {
					if bestFile == nil || f.Length > bestFile.Length {
						bestFile = f
					}
				}
			}
			if bestFile == nil {
				_, _ = e.dropTorrent(ctx, hash)
				continue
			}

			allowed := filenameCheck.allows(ctx, bestFile.Path, candidate.Title, hash)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !allowed {
				_, _ = e.dropTorrent(ctx, hash)
				continue
			}

			mkvPath, err := e.createMKV(hash, candidate.Title, bestFile.ID, bestFile.Length, magnet, item.IMDBID, item.Title, item.Year)
			if err != nil || mkvPath == "" {
				// No stub came of it: the torrent goes unless something else cites it.
				_, _ = e.dropTorrent(ctx, hash)
				continue
			}

			e.changes.Created(e.moviesDir, mkvPath)
			added++
			mkvCreated = true
			break
		}

		if !mkvCreated {
			skipped++
		}

		if err := e.limiter.Wait(ctx); err != nil {
			return ctx.Err()
		}
	}

	e.logger.Printf("[WatchlistSync] Done: %d added, %d skipped", added, skipped)
	return nil
}

// withoutBlacklisted drops the streams whose info hash is blacklisted.
func withoutBlacklisted(streams []prowlarr.Stream, bl BlacklistData) []prowlarr.Stream {
	out := streams[:0:0]
	for _, s := range streams {
		if s.InfoHash != "" && bl.blocksHash(s.InfoHash) {
			continue
		}
		out = append(out, s)
	}
	return out
}

type WatchlistItem struct {
	Title  string
	Year   string
	IMDBID string
	Type   string
}

func (e *WatchlistGoEngine) fetchWatchlist(ctx context.Context) ([]WatchlistItem, error) {
	url := fmt.Sprintf("https://discover.provider.plex.tv/library/sections/watchlist/all?X-Plex-Token=%s&X-Plex-Platform=Web&format=json", e.plexToken)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}

	resp, err := catalog.Do(ctx, e.httpClient, req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	var result struct {
		MediaContainer struct {
			Metadata []map[string]interface{} `json:"Metadata"`
		} `json:"MediaContainer"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, err
	}

	var items []WatchlistItem
	for _, m := range result.MediaContainer.Metadata {
		title, _ := m["title"].(string)
		year := ""
		if y, ok := m["year"].(float64); ok {
			year = fmt.Sprintf("%.0f", y)
		}
		typ, _ := m["type"].(string)

		imdbID := ""
		if guids, ok := m["Guid"].([]interface{}); ok {
			for _, g := range guids {
				if gm, ok := g.(map[string]interface{}); ok {
					if id, ok := gm["id"].(string); ok && strings.HasPrefix(id, "imdb://") {
						imdbID = strings.TrimPrefix(id, "imdb://")
						break
					}
				}
			}
		}

		items = append(items, WatchlistItem{
			Title:  strings.TrimSpace(title),
			Year:   year,
			IMDBID: imdbID,
			Type:   strings.ToLower(typ),
		})
	}

	return items, nil
}

func (e *WatchlistGoEngine) resolveIMDB(ctx context.Context, title, year string) (string, error) {
	if err := e.limiter.Wait(ctx); err != nil {
		return "", err
	}

	tmdbID, err := e.tmdb.SearchMovie(ctx, title, year)
	if err != nil {
		return "", err
	}

	return e.tmdb.ExternalIDs(ctx, tmdbID)
}

func (e *WatchlistGoEngine) buildExistingIndex(ctx context.Context) (map[string]bool, map[string]string) {
	imdbSet := make(map[string]bool)
	titleIndex := make(map[string]string)

	reYear := regexp.MustCompile(`[._]((?:19|20)\d{2})[._]`)
	reIMDB := regexp.MustCompile(`^tt\d+$`)

	filepath.Walk(e.moviesDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || !strings.HasSuffix(strings.ToLower(path), ".mkv") {
			return nil
		}

		data, err := os.ReadFile(path)
		if err != nil || len(data) > 10240 {
			stem := strings.TrimSuffix(filepath.Base(path), ".mkv")
			if m := reYear.FindStringSubmatch(stem); len(m) > 1 {
				yr := m[1]
				idx := strings.Index(stem, m[1])
				if idx > 0 {
					base := regexp.MustCompile(`\W+`).ReplaceAllString(stem[:idx], "")
					titleIndex[base+yr] = path
				}
			}
			return nil
		}

		content := strings.TrimSpace(string(data))
		if strings.HasPrefix(content, "{") {
			var obj map[string]interface{}
			if err := json.Unmarshal([]byte(content), &obj); err == nil {
				if size, ok := obj["size"].(float64); ok && size == 0 {
					return nil
				}
				if imdb, ok := obj["imdb"].(string); ok && reIMDB.MatchString(imdb) {
					imdbSet[imdb] = true
				}
			}
		} else {
			lines := strings.Split(content, "\n")
			if len(lines) >= 4 {
				sizeVal := strings.TrimSpace(lines[1])
				imdbVal := strings.TrimSpace(lines[3])
				if sizeVal == "0" || sizeVal == "" {
					return nil
				}
				if reIMDB.MatchString(imdbVal) {
					imdbSet[imdbVal] = true
				}
			}
		}

		stem := strings.TrimSuffix(filepath.Base(path), ".mkv")
		if m := reYear.FindStringSubmatch(stem); len(m) > 1 {
			yr := m[1]
			idx := strings.Index(stem, m[1])
			if idx > 0 {
				base := regexp.MustCompile(`\W+`).ReplaceAllString(stem[:idx], "")
				titleIndex[base+yr] = path
			}
		}

		return nil
	})

	return imdbSet, titleIndex
}

func (e *WatchlistGoEngine) isAlreadyPresent(item WatchlistItem, imdbSet map[string]bool, titleIndex map[string]string) bool {
	if item.IMDBID != "" && imdbSet[item.IMDBID] {
		return true
	}
	norm := regexp.MustCompile(`\W+`).ReplaceAllString(strings.ToLower(item.Title), "") + item.Year
	return titleIndex[norm] != ""
}

func (e *WatchlistGoEngine) getStreams(ctx context.Context, imdbID, title string, year int) ([]prowlarr.Stream, error) {
	var streams []prowlarr.Stream
	if e.prowlarr != nil {
		// Hashes are resolved for the release the loop picks, not for every candidate.
		ps, _, err := e.prowlarr.FetchCandidates(ctx, imdbID, "movie", title, year, nil)
		if err != nil {
			e.logger.Printf("Prowlarr search failed for %s: %v", title, err)
		}
		for _, s := range ps {
			if s.InfoHash != "" {
				return ps, nil
			}
		}
		// Only hashless releases: they may all fail to resolve, so Torrentio is asked
		// too, as when the unresolved ones were dropped before this point.
		streams = ps
	}

	tioStreams, err := e.torrentio.FetchMovieStreams(ctx, imdbID)
	if err != nil {
		if len(streams) > 0 {
			return streams, nil
		}
		return nil, err
	}

	for _, s := range tioStreams {
		streams = append(streams, prowlarr.Stream{
			Name:     s.Name,
			Title:    s.Title,
			InfoHash: s.InfoHash,
		})
	}

	return streams, nil
}

var (
	reExcludedLangs = regexp.MustCompile(`🇪🇸|🇫🇷|🇩🇪|🇷🇺|🇨🇳|🇯🇵|🇰🇷|🇹🇭|🇵🇹|🇧🇷|🇺🇦|🇵🇱|🇳🇱|🇹🇷|🇸🇦|🇮🇳|🇨🇿|🇭🇺|🇷🇴`)
	reExcludedDubs  = regexp.MustCompile(`(?i)\b(Ukr|Ukrainian|Ger|German|Fra|French|Spa|Spanish|Por|Portuguese|Rus|Russian|Chi|Chinese|Pol|Polish|Tur|Turkish|Ara|Arabic|Hin|Hindi|Cze|Czech|Hun|Hungarian)\s+Dub\b`)
	reGarbage       = regexp.MustCompile(`(?i)webscreener|screener|\bscr\b|\bcam\b|camrip|hdcam|telesync|\bts\b|telecine|\btc\b`)
	re4K            = regexp.MustCompile(`(?i)2160p|4[kK]|uhd`)
	re1080p         = regexp.MustCompile(`1080p`)
	reSize          = regexp.MustCompile(`(?i)💾\s*([\d.]+)\s*(GB|MB)`)
	reSeeders       = regexp.MustCompile(`👤\s*(\d+)`)
)

func extractGB(title string) float64 {
	m := reSize.FindStringSubmatch(title)
	if len(m) >= 3 {
		v := parseFloat(m[1])
		if strings.EqualFold(m[2], "GB") {
			return v
		}
		return v / 1000.0
	}
	return 0.0
}

func extractSeeders(title string) int {
	m := reSeeders.FindStringSubmatch(title)
	if len(m) > 1 {
		return parseInt(m[1])
	}
	return 0
}

func (e *WatchlistGoEngine) pickBestStream(streams []prowlarr.Stream) []prowlarr.Stream {
	type scored struct {
		stream prowlarr.Stream
		score  int
		is4K   bool
	}

	var candidates []scored
	for _, s := range streams {
		title := s.Title
		seeders := extractSeeders(title)
		if seeders < e.weights.MinSeeders {
			continue
		}
		if reExcludedLangs.MatchString(title) {
			continue
		}
		if reExcludedDubs.MatchString(title) {
			continue
		}
		if reGarbage.MatchString(title) {
			continue
		}

		gb := extractGB(title)
		is4K := re4K.MatchString(title)

		if is4K {
			if gb != 0 && (gb < float64(e.weights.Min4KGB) || gb > float64(e.weights.Max4KGB)) {
				continue
			}
		} else {
			if gb == 0 || gb < float64(e.weights.Min1080pGB) || gb > float64(e.weights.Max1080pGB) {
				continue
			}
		}

		sc := scoreMovieRelease(title, seeders, gb, is4K, e.weights, e.preferredLang)
		if sc <= 0 {
			continue
		}

		candidates = append(candidates, scored{stream: s, score: sc, is4K: is4K})
	}

	// Same rule as the movie engine: score first, 4K only as tie-break.
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].score != candidates[j].score {
			return candidates[i].score > candidates[j].score
		}
		return candidates[i].is4K && !candidates[j].is4K
	})

	result := make([]prowlarr.Stream, 0, len(candidates))
	for _, c := range candidates {
		result = append(result, c.stream)
	}

	return result
}

func (e *WatchlistGoEngine) createMKV(hash, streamTitle string, fileIndex int, fileSize int64, magnet, imdbID, movieTitle, year string) (string, error) {
	streamURL := fmt.Sprintf("%s/stream?link=%s&index=%d&play", e.gostorm.baseURL, hash, fileIndex)

	qtag := ""
	st := strings.ToLower(streamTitle)
	if re4K.MatchString(st) {
		qtag = "2160p"
	} else if re1080p.MatchString(st) {
		qtag = "1080p"
	}
	if regexp.MustCompile(`(?i)\bdv\b|dovi|dolby.?vision`).MatchString(st) {
		qtag += "_DV"
	} else if regexp.MustCompile(`(?i)hdr|hdr10\+?`).MatchString(st) {
		qtag += "_HDR"
	}

	base := cleanFilename(movieTitle + "_" + year)
	if qtag != "" {
		base += "_" + qtag
	}
	filename := fmt.Sprintf("%s_%s.mkv", base, hash[len(hash)-8:])
	path := filepath.Join(e.moviesDir, filename)

	data := map[string]interface{}{
		"url":    streamURL,
		"size":   fileSize,
		"magnet": magnet,
		"imdb":   imdbID,
	}

	jsonData, err := json.Marshal(data)
	if err != nil {
		return "", err
	}

	if err := os.MkdirAll(e.moviesDir, 0755); err != nil {
		return "", err
	}

	if err := library.WriteStubData(path, jsonData); err != nil {
		return "", err
	}

	return path, nil
}

func cleanFilename(s string) string {
	s = library.SanitizeMovieName(s)
	if len(s) <= 90 {
		return s
	}
	cut := 90
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return strings.TrimRight(s[:cut], "_")
}

func parseFloat(s string) float64 {
	var f float64
	fmt.Sscanf(s, "%f", &f)
	return f
}

func parseInt(s string) int {
	var i int
	fmt.Sscanf(s, "%d", &i)
	return i
}
