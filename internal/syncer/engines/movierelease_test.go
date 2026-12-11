package engines

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tiramisu/internal/catalog/tmdb"
	"tiramisu/internal/config"
)

func TestMovieReleaseTitleBeforeAdd(t *testing.T) {
	for _, tc := range []struct {
		name, mode                               string
		fallback, metadataFailure, filenameCheck bool
		wantAdded                                []string
	}{
		{"default report", "default", false, false, false, []string{movieMatchHash}},
		{"report retains candidate", "report", false, false, false, []string{movieMatchHash}},
		{"off", "off", false, false, false, []string{movieMatchHash}},
		{"unknown mode", "typo", false, false, false, []string{movieMatchHash}},
		{"enforce before add", "enforce", false, false, false, nil},
		{"next candidate", "enforce", true, false, false, []string{movieMatchFallbackHash}},
		{"missing metadata accepts", "enforce", false, true, false, []string{movieMatchHash}},
		{"shared metadata with filename check", "report", false, false, true, []string{movieMatchHash}},
	} {
		for _, watchlist := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/watchlist=%v", tc.name, watchlist), func(t *testing.T) {
				var finds, aliases atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch {
					case strings.HasPrefix(r.URL.Path, "/find/"):
						finds.Add(1)
						if tc.metadataFailure {
							w.WriteHeader(404)
							return
						}
						fmt.Fprint(w, `{"movie_results":[{"id":1,"title":"Dune","original_title":"Dune","release_date":"2021-09-15"}]}`)
					case r.URL.Path == "/movie/1/alternative_titles":
						aliases.Add(1)
						fmt.Fprint(w, `{"titles":[{"title":"Dune: Part One"}]}`)
					case strings.Contains(r.URL.Path, "/stream/"):
						streams := []map[string]string{{"name": "Torrentio 4K", "title": "Dune.1984.2160p.DV.BluRay.x265-GROUP\n👤 50\n💾 12 GB", "infoHash": movieMatchHash}}
						if tc.fallback {
							streams = append(streams, map[string]string{"name": "Torrentio 4K", "title": "Dune.2021.2160p.BluRay.x265-GROUP\n👤 50\n💾 12 GB", "infoHash": movieMatchFallbackHash})
						}
						_ = json.NewEncoder(w).Encode(map[string]any{"streams": streams})
					case strings.Contains(r.URL.Path, "/watchlist/"):
						fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{"type":"movie","title":"Dune","year":2021,"Guid":[{"id":"imdb://tt0000001"}]}]}}`)
					default:
						w.WriteHeader(404)
					}
				}))
				defer server.Close()
				old := tmdb.SetBaseURLForTest(server.URL)
				defer tmdb.SetBaseURLForTest(old)
				b := &movieMatchBackend{files: map[string][]FileStat{movieMatchHash: {{ID: 1, Path: "Dune.2021.2160p.mkv", Length: 12 << 30}}, movieMatchFallbackHash: {{ID: 1, Path: "Dune.2021.2160p.mkv", Length: 12 << 30}}}}
				mode := tc.mode
				if mode == "default" {
					c, err := config.Resolve([]byte(`{}`), config.Env{})
					if err != nil {
						t.Fatal(err)
					}
					mode = c.MovieReleaseTitleCheck
				}
				filenameMode := "off"
				if tc.filenameCheck {
					filenameMode = "enforce"
				}
				var logs bytes.Buffer
				dir := t.TempDir()
				if watchlist {
					e := NewWatchlistSyncer(WatchlistSyncerConfig{MovieReleaseTitleCheck: mode, MovieFilenameCheck: filenameMode, Torrents: b, GoStormURL: "http://test", TorrentioURL: server.URL, MoviesDir: dir, LogsDir: t.TempDir()}).engine
					e.logger = log.New(&logs, "", 0)
					u, _ := url.Parse(server.URL)
					e.httpClient = &http.Client{Transport: movieMatchTransport{u, http.DefaultTransport}}
					if err := e.Run(context.Background()); err != nil {
						t.Fatal(err)
					}
				} else {
					e := NewMoviesSyncer(MoviesSyncerConfig{MovieReleaseTitleCheck: mode, MovieFilenameCheck: filenameMode, Torrents: b, GoStormURL: "http://test", TorrentioURL: server.URL, MoviesDir: dir, StateDir: t.TempDir(), LogsDir: t.TempDir()}).engine
					e.logger = log.New(&logs, "", 0)
					e.evaluateTitle(context.Background(), "tt0000001", "Dune", "2021-09-15", 2021, movieFile{}, map[string]bool{})
					if len(e.noMKVCache) != 0 || len(e.blacklist.Hashes) != 0 {
						t.Fatal("release-title check banned a hash")
					}
					if mode == "enforce" && !tc.fallback && !tc.metadataFailure && e.recheckCache["tt0000001"].Reason != "release_title_mismatch" {
						t.Fatal("missing title-scoped retry delay")
					}
				}
				if strings.Join(b.added, ",") != strings.Join(tc.wantAdded, ",") {
					t.Fatalf("added=%v want=%v", b.added, tc.wantAdded)
				}
				if len(b.removed) != 0 {
					t.Fatalf("release check removed torrents: %v", b.removed)
				}
				stubs, _ := filepath.Glob(filepath.Join(dir, "*.mkv"))
				if len(stubs) != len(tc.wantAdded) {
					t.Fatalf("stubs=%v", stubs)
				}
				wantFinds := int32(1)
				if mode == "off" || mode == "typo" {
					wantFinds = 0
				}
				if finds.Load() != wantFinds {
					t.Fatalf("finds=%d want=%d", finds.Load(), wantFinds)
				}
				if !tc.metadataFailure && aliases.Load() != wantFinds {
					t.Fatalf("aliases=%d want=%d", aliases.Load(), wantFinds)
				}
				if wantFinds > 0 && !tc.metadataFailure {
					for _, field := range []string{"[MovieReleaseMatch]", "release=", "Dune.1984.2160p", "expected_titles=", "Dune: Part One", "expected_year=2021", "reason=year_mismatch"} {
						if !strings.Contains(logs.String(), field) {
							t.Fatalf("missing %q in logs: %s", field, logs.String())
						}
					}
				}
			})
		}
	}
}

func TestMovieReleaseNamesUseFilenameMatcher(t *testing.T) {
	for _, tc := range []struct {
		name   string
		titles []string
		year   int
		reject bool
	}{
		{"Dune.1984", []string{"Dune"}, 2021, true},
		{"Dune.1984.2160p.BluRay.x265-GROUP", []string{"Dune"}, 2021, true},
		{"Dune.2021.2160p.WEB-DL.DDP5.1.H.265-GROUP", []string{"Dune"}, 2021, false},
		{"Dune.Part.Two.2024.2160p", []string{"Dune: Part Three"}, 2026, true},
		{"Dune.2.2024.2160p", []string{"Dune: Part Two"}, 2024, false},
		{"Il.Padrino.1972.1080p.BluRay", []string{"The Godfather", "Il Padrino"}, 1972, false},
		{"Amelie.2001.FRENCH.1080p", []string{"Amélie"}, 2001, false},
		{"Alien.Directors.Cut.1979.2160p.BluRay", []string{"Alien"}, 1979, false},
		{"[YTS.MX] The Matrix (1999) 1080p", []string{"The Matrix"}, 1999, false},
		{"The.Matrix.iTA.ENG.1999.1080p", []string{"The Matrix"}, 1999, false},
		{"Unknown.Localized.Name.1999.1080p", []string{"The Matrix"}, 1999, false},
		{"tt0133093.1999.1080p", []string{"The Matrix"}, 1999, false},
		{"Dune\n👤 1984\n💾 12 GB", []string{"Dune"}, 2021, false},
		{"Blade.Runner.2049", []string{"Blade Runner 2049"}, 2017, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, name := range []string{tc.name, tc.name + ".mkv"} {
				match, decidable := fileMatchesMovie(name, tc.titles, tc.year)
				v := movieFilenameValidator{mode: "enforce", loaded: true, titles: tc.titles, year: tc.year, logger: log.New(io.Discard, "", 0)}
				fileAllowed := v.allows(context.Background(), name, name, movieMatchHash)
				releaseAllowed := v.allowsRelease(context.Background(), "enforce", name, movieMatchHash)
				if fileAllowed != releaseAllowed || fileAllowed != (match || !decidable) {
					t.Fatal("release and filename checks disagree")
				}
				if (!match && decidable) != tc.reject {
					t.Fatalf("%q rejection=%v want=%v", name, !match && decidable, tc.reject)
				}
			}
		})
	}
}

func TestMovieReleaseSafetyAndCooldown(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		dead, cancel, addFail bool
	}{
		{name: "live entry retained"},
		{name: "dead entry reaped", dead: true},
		{name: "other add failure keeps dead entry", dead: true, addFail: true},
		{name: "cancel preserves dead entry", dead: true, cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var finds atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasPrefix(r.URL.Path, "/find/"):
					finds.Add(1)
					if tc.cancel {
						cancel()
					}
					fmt.Fprint(w, `{"movie_results":[{"id":1,"title":"Dune","release_date":"2021-09-15"}]}`)
				case strings.Contains(r.URL.Path, "alternative_titles"):
					fmt.Fprint(w, `{"titles":[]}`)
				default:
					streams := []map[string]string{{"name": "Torrentio 4K", "title": "Dune.1984.2160p.DV\n👤 50\n💾 12 GB", "infoHash": movieMatchHash}}
					if tc.addFail {
						streams = append(streams, map[string]string{"name": "Torrentio 4K", "title": "Dune.2021.2160p\n👤 50\n💾 12 GB", "infoHash": movieMatchFallbackHash})
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"streams": streams})
				}
			}))
			defer server.Close()
			oldURL := tmdb.SetBaseURLForTest(server.URL)
			defer tmdb.SetBaseURLForTest(oldURL)
			b := &movieMatchBackend{files: map[string][]FileStat{}, addErrors: map[string]error{}}
			if tc.addFail {
				b.addErrors[movieMatchFallbackHash] = fmt.Errorf("engine unavailable")
			}
			e := NewMovieGoEngine(MovieEngineConfig{MovieReleaseTitleCheck: "enforce", MovieFilenameCheck: "off", Torrents: b, GoStormURL: "http://test", TorrentioURL: server.URL, MoviesDir: t.TempDir(), StateDir: t.TempDir(), LogsDir: t.TempDir(), Weights: config.DefaultMovieWeights()})
			old := filepath.Join(t.TempDir(), "existing.mkv")
			if err := os.WriteFile(old, []byte("existing"), 0600); err != nil {
				t.Fatal(err)
			}
			e.deadTitles["tt0000001"] = tc.dead
			existing := movieFile{path: old, hash: strings.Repeat("d", 40)}
			e.evaluateTitle(ctx, "tt0000001", "Dune", "2021-09-15", 2021, existing, map[string]bool{})
			_, err := os.Stat(old)
			wantRemoved := tc.dead && !tc.cancel && !tc.addFail
			if os.IsNotExist(err) != wantRemoved {
				t.Fatalf("removed=%v want=%v", os.IsNotExist(err), wantRemoved)
			}
			for _, hash := range b.added {
				if hash == movieMatchHash {
					t.Fatal("rejected candidate added")
				}
			}
			if len(e.noMKVCache) != 0 {
				t.Fatal("release-title check populated global hash cache")
			}
			if tc.cancel {
				if len(e.recheckCache)+len(e.addFailCache) != 0 || len(b.added)+len(b.removed) != 0 {
					t.Fatal("cancelled check mutated candidate/library state")
				}
				return
			}
			if e.recheckCache["tt0000001"].Reason != "release_title_mismatch" {
				t.Fatal("missing title cooldown")
			}
			before := finds.Load()
			e.evaluateTitle(ctx, "tt0000001", "Dune", "2021-09-15", 2021, existing, map[string]bool{})
			if finds.Load() != before {
				t.Fatal("cooldown did not suppress recheck")
			}
			e.evaluateTitle(ctx, "tt0000002", "Dune", "2021-09-15", 2021, movieFile{}, map[string]bool{})
			if finds.Load() != before+1 {
				t.Fatal("cooldown leaked across IMDb IDs")
			}
			entry := e.recheckCache["tt0000001"]
			entry.TS = time.Now().Add(-recheckCacheTTL - time.Second).Unix()
			e.recheckCache["tt0000001"] = entry
			delete(e.addFailCache, "tt0000001")
			e.evaluateTitle(ctx, "tt0000001", "Dune", "2021-09-15", 2021, existing, map[string]bool{})
			if finds.Load() != before+2 {
				t.Fatal("expired cooldown suppressed retry")
			}
		})
	}
}

func TestWatchlistReleaseCancellation(t *testing.T) {
	for _, mode := range []string{"report", "enforce"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			f := newMovieMatchFixture(t, 200, 200, false, cancel)
			watch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{"type":"movie","title":"Aridia: Part Three","year":2026,"Guid":[{"id":"imdb://tt0000001"}]}]}}`)
			}))
			defer watch.Close()
			b := &movieMatchBackend{}
			dir := t.TempDir()
			e := NewWatchlistGoEngine(WatchlistConfig{MovieReleaseTitleCheck: mode, MovieFilenameCheck: "off", Torrents: b, GoStormURL: "http://test", TorrentioURL: f.url, MoviesDir: dir, LogsDir: t.TempDir(), Weights: config.DefaultMovieWeights()})
			u, _ := url.Parse(watch.URL)
			e.httpClient = &http.Client{Transport: movieMatchTransport{u, http.DefaultTransport}}
			if err := e.Run(ctx); !errors.Is(err, context.Canceled) {
				t.Fatalf("got %v, want cancellation", err)
			}
			if len(b.added)+len(b.removed) != 0 {
				t.Fatal("cancelled release check touched torrents")
			}
			stubs, _ := filepath.Glob(filepath.Join(dir, "*.mkv"))
			if len(stubs) != 0 {
				t.Fatal("cancelled release check created a stub")
			}
		})
	}
}

func TestReleaseCooldownIgnoredOutsideEnforce(t *testing.T) {
	for _, mode := range []string{"off", "report", "typo"} {
		t.Run(mode, func(t *testing.T) {
			f := newMovieMatchFixture(t, 200, 200, false)
			b := &movieMatchBackend{files: map[string][]FileStat{movieMatchHash: {{ID: 1, Path: "Aridia.Part.Three.2026.mkv", Length: 12 << 30}}}}
			e := NewMovieGoEngine(MovieEngineConfig{MovieReleaseTitleCheck: mode, MovieFilenameCheck: "off", Torrents: b, GoStormURL: "http://test", TorrentioURL: f.url, MoviesDir: t.TempDir(), StateDir: t.TempDir(), LogsDir: t.TempDir(), Weights: config.DefaultMovieWeights()})
			e.recheckCache["tt0000001"] = CacheEntry{Reason: "release_title_mismatch", TS: time.Now().Unix()}
			if !e.evaluateTitle(context.Background(), "tt0000001", "Aridia: Part Three", "2026-12-18", 2026, movieFile{}, map[string]bool{}) {
				t.Fatal("enforcement cache affected non-enforcing mode")
			}
		})
	}
}
