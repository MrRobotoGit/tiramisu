package engines

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tiramisu/internal/config"
	"tiramisu/internal/metadb"
	"tiramisu/internal/prowlarr"
)

// These filenames are the public review examples, not private library records.
func TestMovieFilenameReviewExamples(t *testing.T) {
	for _, tc := range []struct {
		file   string
		titles []string
		year   int
	}{
		{"[YTS.MX] The Matrix (1999) 1080p.mp4", []string{"The Matrix"}, 1999},
		{"www.UIndex.org    -    The Matrix 1999 1080p.mkv", []string{"The Matrix"}, 1999},
		{"The.Matrix.iTA.ENG.1999.1080p.mkv", []string{"The Matrix"}, 1999},
		{"Mission.Impossible.Dead.Reckoning.2023.1080p.mkv", []string{"Mission: Impossible - Dead Reckoning Part One"}, 2023},
		{"Dune.2.2024.2160p.mkv", []string{"Dune: Part Two"}, 2024},
		{"tt0133093.1999.1080p.mkv", []string{"The Matrix"}, 1999},
		{"Matrix.1999.mkv", []string{"The Matrix"}, 1999},
		{"[GROUP][SITE] site.example - The.Matrix.1999.4K.HDR.DV.10bit.mkv", []string{"The Matrix"}, 1999},
		{"The.Matrix.MULTI.DUAL.SUB.1999.1080p.mkv", []string{"The Matrix"}, 1999},
		{"The.Matrix.1999.Criterion.1080p.mkv", []string{"The Matrix"}, 1999},
		{"Spider-Man.Into.the.Spider-Verse.2018.1080p.mkv", []string{"Spider-Man: Into the Spider-Verse"}, 2018},
		{"Il.Padrino.1972.1080p.mkv", []string{"The Godfather", "Il Padrino"}, 1972},
	} {
		t.Run(tc.file, func(t *testing.T) {
			matched, decidable := fileMatchesMovie(tc.file, tc.titles, tc.year)
			if !matched && decidable {
				t.Fatal("valid or ambiguous review example rejected")
			}
		})
	}
}

func TestMovieFilenameConservativeContradictions(t *testing.T) {
	for _, tc := range []struct {
		name, file       string
		titles           []string
		year             int
		match, decidable bool
	}{
		{"different installment", "Aridia.2.2026.2160p.mkv", []string{"Aridia: Part Three"}, 2026, false, true},
		{"different named sequel", "Sentinels.Last.Stand.2026.2160p.mkv", []string{"Sentinels: Reckoning"}, 2026, false, true},
		{"prefix cannot hide year", "The.Matrix.iTA.ENG.1984.1080p.mkv", []string{"The Matrix"}, 1999, false, true},
		{"unknown translation", "Unrelated.Localized.Name.1999.1080p.mkv", []string{"The Matrix"}, 1999, true, false},
		{"article is not identity", "The.Unknown.1999.1080p.mkv", []string{"The Matrix"}, 1999, true, false},
		{"missing subtitle", "Aridia.2026.2160p.mkv", []string{"Aridia: Part Three"}, 2026, true, false},
		{"ambiguous alias wins", "Aridia.2026.2160p.mkv", []string{"Aridia: Part Three", "Other Title"}, 2026, true, false},
		{"id undecidable", "tt0000001.1999.1080p.mkv", []string{"The Matrix"}, 1999, true, false},
		{"leading language word is a title", "Dual.2022.1080p.mkv", []string{"Dual"}, 2022, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, d := fileMatchesMovie(tc.file, tc.titles, tc.year)
			if m != tc.match || d != tc.decidable {
				t.Fatalf("got %v,%v want %v,%v", m, d, tc.match, tc.decidable)
			}
		})
	}
}

func TestMovieFilenameRecheckAndReaper(t *testing.T) {
	for _, tc := range []struct {
		name                                                    string
		second, dead, addFail, cached, belowQuality, incomplete bool
		removeOld                                               bool
	}{
		{name: "only mismatches permit reaping dead stub", dead: true, removeOld: true},
		{name: "only mismatches keep live stub"},
		{name: "incomplete search keeps dead stub", dead: true, incomplete: true},
		{name: "other dead candidate permits reaping", second: true, dead: true, removeOld: true},
		{name: "cached dead candidate permits reaping", second: true, dead: true, cached: true, removeOld: true},
		{name: "other candidate below quality bar permits reaping", second: true, dead: true, belowQuality: true, removeOld: true},
		{name: "add failure keeps search inconclusive", second: true, dead: true, addFail: true},
		{name: "live existing stub retained", second: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMovieMatchFixture(t, 200, 200, tc.second)
			b := &movieMatchBackend{files: map[string][]FileStat{movieMatchHash: {{ID: 1, Path: "Aridia Part One (2021).mkv", Length: 12 << 30}}}, infoErrors: map[string]error{}, addErrors: map[string]error{}}
			if tc.second {
				b.infoErrors[movieMatchFallbackHash] = fmt.Errorf("metadata unavailable")
			}
			if tc.addFail {
				b.addErrors[movieMatchFallbackHash] = fmt.Errorf("engine unavailable")
			}
			dir := t.TempDir()
			old := filepath.Join(dir, "existing.mkv")
			oldHash := strings.Repeat("d", 40)
			if err := os.WriteFile(old, []byte("existing"), 0600); err != nil {
				t.Fatal(err)
			}
			e := NewMovieGoEngine(MovieEngineConfig{Torrents: b, GoStormURL: "http://test", TorrentioURL: f.url, MoviesDir: dir, StateDir: t.TempDir(), LogsDir: t.TempDir(), Weights: config.DefaultMovieWeights(), MovieFilenameCheck: "enforce"})
			e.deadTitles["tt0000001"] = tc.dead
			if tc.incomplete {
				// The fixture returns 404 for Prowlarr requests, while Torrentio succeeds.
				e.prowlarr = prowlarr.NewClient(prowlarr.ConfigProwlarr{Enabled: true, URL: f.url})
			}
			if tc.cached {
				e.noMKVCache[movieMatchFallbackHash] = CacheEntry{Reason: "dead_swarm", TS: time.Now().Unix()}
			}
			existing := movieFile{path: old, hash: oldHash}
			if tc.belowQuality {
				candidates, _, err := e.getMovieStreams(context.Background(), "tt0000001", "Aridia: Part Three", 2026)
				if err != nil || len(candidates) != 2 {
					t.Fatalf("candidates=%v err=%v", candidates, err)
				}
				existing.score = int(float64(candidates[0].QualityScore+candidates[1].QualityScore) / 2 / mMovieUpgradePct)
				if blocked, _ := candidateBlocked(true, candidates[0].QualityScore, existing.score); blocked {
					t.Fatal("first candidate must pass quality bar")
				}
				if _, drop := candidateBlocked(true, candidates[1].QualityScore, existing.score); !drop {
					t.Fatal("second candidate must fail quality bar")
				}
			}
			e.evaluateTitle(context.Background(), "tt0000001", "Aridia: Part Three", "2026-12-18", 2026, existing, map[string]bool{})
			_, err := os.Stat(old)
			if os.IsNotExist(err) != tc.removeOld {
				t.Fatalf("old stub removed=%v want %v", os.IsNotExist(err), tc.removeOld)
			}
			if e.recheckCache["tt0000001"].Reason != "filename_mismatch" {
				t.Fatal("missing title-scoped cooldown")
			}
			if _, ok := e.noMKVCache[movieMatchHash]; ok {
				t.Fatal("filename rejection cached globally by hash")
			}
			before := len(b.added)
			e.evaluateTitle(context.Background(), "tt0000001", "Aridia: Part Three", "2026-12-18", 2026, existing, map[string]bool{})
			if len(b.added) != before {
				t.Fatal("recheck retried a rejected candidate immediately")
			}
		})
	}
}

func TestMovieFilenameCooldownSurvivesDeadFlagAndRestart(t *testing.T) {
	f := newMovieMatchFixture(t, 200, 200, false)
	b := &movieMatchBackend{files: map[string][]FileStat{movieMatchHash: {{ID: 1, Path: "Aridia Part One (2021).mkv", Length: 12 << 30}}}}
	db, err := metadb.New(filepath.Join(t.TempDir(), "state.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg := MovieEngineConfig{Torrents: b, GoStormURL: "http://test", TorrentioURL: f.url, MoviesDir: t.TempDir(), StateDir: t.TempDir(), LogsDir: t.TempDir(), Weights: config.DefaultMovieWeights(), MovieFilenameCheck: "enforce", DB: db}
	e := NewMovieGoEngine(cfg)
	e.evaluateTitle(context.Background(), "tt0000001", "Aridia: Part Three", "2026-12-18", 2026, movieFile{}, map[string]bool{})
	e.saveAllCaches()
	reloaded := NewMovieGoEngine(cfg)
	now := time.Now().Unix()
	oldHash := strings.Repeat("d", 40)
	_, err = db.SQL().Exec(`INSERT INTO metadata_failures(hash,fail_count,first_fail,last_fail) VALUES(?,?,?,?)`, oldHash, 4, now-49*3600, now)
	if err != nil {
		t.Fatal(err)
	}
	reloaded.flagDeadTitles(map[string]movieFile{"tt0000001": {hash: oldHash, path: "existing.mkv"}})
	if !reloaded.deadTitles["tt0000001"] {
		t.Fatal("test failed to flag existing dead release")
	}
	reloaded.evaluateTitle(context.Background(), "tt0000001", "Aridia: Part Three", "2026-12-18", 2026, movieFile{}, map[string]bool{})
	if len(b.added) != 1 {
		t.Fatal("restart or dead flag erased filename cooldown")
	}
	// A different requested movie is still evaluated with the same torrent hash.
	reloaded.evaluateTitle(context.Background(), "tt0000002", "Aridia: Part Three", "2026-12-18", 2026, movieFile{}, map[string]bool{})
	if len(b.added) != 2 {
		t.Fatal("cooldown leaked to a different IMDb ID")
	}
	entry := reloaded.recheckCache["tt0000001"]
	entry.TS = time.Now().Add(-recheckNoFileTTL - time.Second).Unix()
	reloaded.recheckCache["tt0000001"] = entry
	reloaded.evaluateTitle(context.Background(), "tt0000001", "Aridia: Part Three", "2026-12-18", 2026, movieFile{}, map[string]bool{})
	if len(b.added) != 3 {
		t.Fatal("expired cooldown still suppressed retry")
	}
}

func TestMovieFilenameCooldownDoesNotAffectReportOrOff(t *testing.T) {
	for _, mode := range []string{"report", "off"} {
		t.Run(mode, func(t *testing.T) {
			f := newMovieMatchFixture(t, 200, 200, false)
			b := &movieMatchBackend{files: map[string][]FileStat{movieMatchHash: {{ID: 1, Path: "Aridia Part One (2021).mkv", Length: 12 << 30}}}}
			e := NewMovieGoEngine(MovieEngineConfig{Torrents: b, GoStormURL: "http://test", TorrentioURL: f.url, MoviesDir: t.TempDir(), StateDir: t.TempDir(), LogsDir: t.TempDir(), Weights: config.DefaultMovieWeights(), MovieFilenameCheck: mode})
			e.recheckCache["tt0000001"] = CacheEntry{Reason: "filename_mismatch", TS: time.Now().Unix()}
			if !e.evaluateTitle(context.Background(), "tt0000001", "Aridia: Part Three", "2026-12-18", 2026, movieFile{}, map[string]bool{}) {
				t.Fatal("old enforcement cooldown affected new mode")
			}
		})
	}
}

func TestMovieFilenameCancellationStopsSync(t *testing.T) {
	for _, mode := range []string{"report", "enforce"} {
		for _, phase := range []string{"metadata", "metadata error", "title lookup"} {
			for _, watchlist := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/watchlist=%v", mode, phase, watchlist), func(t *testing.T) {
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					f := newMovieMatchFixture(t, 200, 200, false, func() {
						if phase == "title lookup" {
							cancel()
						}
					})
					b := &movieMatchBackend{files: map[string][]FileStat{movieMatchHash: {{ID: 1, Path: "Aridia Part One (2021).mkv", Length: 12 << 30}}}}
					if phase != "title lookup" {
						b.onInfo = cancel
					}
					if phase == "metadata error" {
						b.infoErrors = map[string]error{movieMatchHash: context.Canceled}
					}
					dir := t.TempDir()
					if watchlist {
						server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{"type":"movie","title":"Aridia: Part Three","year":2026,"Guid":[{"id":"imdb://tt0000001"}]}]}}`)
						}))
						defer server.Close()
						u, _ := url.Parse(server.URL)
						e := NewWatchlistGoEngine(WatchlistConfig{Torrents: b, GoStormURL: "http://test", TorrentioURL: f.url, MoviesDir: dir, LogsDir: t.TempDir(), Weights: config.DefaultMovieWeights(), MovieFilenameCheck: mode})
						e.httpClient = &http.Client{Transport: movieMatchTransport{u, http.DefaultTransport}}
						if err := e.Run(ctx); !errors.Is(err, context.Canceled) {
							t.Fatalf("got %v, want cancellation", err)
						}
					} else {
						old := filepath.Join(t.TempDir(), "existing.mkv")
						if err := os.WriteFile(old, []byte("existing"), 0600); err != nil {
							t.Fatal(err)
						}
						e := NewMovieGoEngine(MovieEngineConfig{Torrents: b, GoStormURL: "http://test", TorrentioURL: f.url, MoviesDir: dir, StateDir: t.TempDir(), LogsDir: t.TempDir(), Weights: config.DefaultMovieWeights(), MovieFilenameCheck: mode})
						e.deadTitles["tt0000001"] = true
						if e.evaluateTitle(ctx, "tt0000001", "Aridia: Part Three", "2026-12-18", 2026, movieFile{path: old, hash: strings.Repeat("d", 40)}, map[string]bool{}) {
							t.Fatal("cancelled sync created a stub")
						}
						if len(e.noMKVCache)+len(e.recheckCache)+len(e.addFailCache)+len(e.noStreamsCache) != 0 {
							t.Fatal("cancellation wrote a negative cache")
						}
						if data, err := os.ReadFile(old); err != nil || string(data) != "existing" {
							t.Fatal("cancellation changed existing stub")
						}
					}
					if len(b.removed) != 0 {
						t.Fatalf("cancellation removed torrents: %v", b.removed)
					}
					stubs, err := filepath.Glob(filepath.Join(dir, "*.mkv"))
					if err != nil || len(stubs) != 0 {
						t.Fatalf("stubs=%v err=%v", stubs, err)
					}
				})
			}
		}
	}
}
