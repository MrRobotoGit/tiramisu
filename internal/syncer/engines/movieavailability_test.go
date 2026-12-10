package engines

import (
	"context"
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
)

func TestMovieHomeReleaseBeforeSearch(t *testing.T) {
	for _, tc := range []struct {
		name, dates, find             string
		enabled, allow, retry, cancel bool
		status                        int
	}{
		{name: "default permits future movie", allow: true},
		{name: "future digital deferred", enabled: true, dates: `[{"type":4,"release_date":"2999-01-01T00:00:00.000Z"}]`, retry: true},
		{name: "digital released", enabled: true, dates: `[{"type":4,"release_date":"2000-01-01T00:00:00.000Z"}]`, allow: true},
		{name: "physical released", enabled: true, dates: `[{"type":5,"release_date":"2000-01-01T00:00:00.000Z"}]`, allow: true},
		{name: "theatrical only", enabled: true, dates: `[{"type":3,"release_date":"2000-01-01T00:00:00.000Z"}]`},
		{name: "missing dates", enabled: true, dates: `[]`},
		{name: "malformed date", enabled: true, dates: `[{"type":4,"release_date":"unknown"}]`},
		{name: "lookup failure retried", enabled: true, status: 404, retry: true},
		{name: "missing movie", enabled: true, find: `[]`},
		{name: "ambiguous movie", enabled: true, find: `[{"id":1},{"id":2}]`},
		{name: "cancel during lookup", enabled: true, cancel: true},
	} {
		for _, watchlist := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/watchlist=%v", tc.name, watchlist), func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				var lookups, releases, searches atomic.Int32
				var ready atomic.Bool
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch {
					case strings.HasPrefix(r.URL.Path, "/find/"):
						lookups.Add(1)
						find := tc.find
						if find == "" {
							find = `[{"id":1,"title":"Aridia: Prophecy","release_date":"2999-01-01"}]`
						}
						fmt.Fprintf(w, `{"movie_results":%s}`, find)
					case r.URL.Path == "/movie/1/release_dates":
						releases.Add(1)
						if tc.cancel {
							cancel()
						}
						if tc.status != 0 && !ready.Load() {
							w.WriteHeader(tc.status)
							return
						}
						dates := tc.dates
						if dates == "" {
							dates = `[]`
						}
						if ready.Load() {
							dates = `[{"type":4,"release_date":"2000-01-01T00:00:00.000Z"}]`
						}
						fmt.Fprintf(w, `{"id":1,"results":[{"iso_3166_1":"JP","release_dates":%s}]}`, dates)
					case strings.Contains(r.URL.Path, "/stream/"):
						searches.Add(1)
						fmt.Fprintf(w, `{"streams":[{"name":"Torrentio 4K","title":"Aridia.Prophecy.2999.2160p\n👤 50\n💾 12 GB","infoHash":%q}]}`, movieMatchHash)
					case strings.Contains(r.URL.Path, "/watchlist/"):
						fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{"type":"movie","title":"Aridia: Prophecy","year":2999,"Guid":[{"id":"imdb://tt0000001"}]}]}}`)
					default:
						w.WriteHeader(404)
					}
				}))
				defer server.Close()
				oldURL := tmdb.SetBaseURLForTest(server.URL)
				defer tmdb.SetBaseURLForTest(oldURL)
				b := &movieMatchBackend{files: map[string][]FileStat{movieMatchHash: {{ID: 1, Path: "Aridia.Prophecy.2999.2160p.mkv", Length: 12 << 30}}}}
				dir := t.TempDir()
				var run func()
				if watchlist {
					e := NewWatchlistSyncer(WatchlistSyncerConfig{MovieRequireHomeRelease: tc.enabled, MovieFilenameCheck: "off", Torrents: b, GoStormURL: "http://test", TorrentioURL: server.URL, MoviesDir: dir, LogsDir: t.TempDir()}).engine
					e.logger = log.New(io.Discard, "", 0)
					u, _ := url.Parse(server.URL)
					e.httpClient = &http.Client{Transport: movieMatchTransport{u, http.DefaultTransport}}
					run = func() {
						err := e.Run(ctx)
						if tc.cancel && !errors.Is(err, context.Canceled) {
							t.Fatalf("want cancellation, got %v", err)
						}
						if !tc.cancel && err != nil {
							t.Fatal(err)
						}
					}
				} else {
					e := NewMoviesSyncer(MoviesSyncerConfig{MovieRequireHomeRelease: tc.enabled, MovieFilenameCheck: "off", Torrents: b, GoStormURL: "http://test", TorrentioURL: server.URL, MoviesDir: dir, StateDir: t.TempDir(), LogsDir: t.TempDir()}).engine
					e.logger = log.New(io.Discard, "", 0)
					// A skipped availability lookup must not feed the dead-stub reaper.
					old := filepath.Join(t.TempDir(), "existing.mkv")
					if err := os.WriteFile(old, []byte("existing"), 0600); err != nil {
						t.Fatal(err)
					}
					e.deadTitles["tt0000001"] = true
					run = func() {
						e.evaluateTitle(ctx, "tt0000001", "Aridia: Prophecy", "2999-01-01", 2999, movieFile{path: old, hash: movieMatchFallbackHash}, map[string]bool{})
						if tc.enabled && !tc.allow && !ready.Load() {
							if len(e.recheckCache)+len(e.noMKVCache)+len(e.noStreamsCache)+len(e.addFailCache) != 0 {
								t.Fatal("availability deferral poisoned caches")
							}
							if data, err := os.ReadFile(old); err != nil || string(data) != "existing" {
								t.Fatal("availability deferral changed old stub")
							}
						}
					}
				}
				run()
				if len(b.added) != movieMatchBoolInt(tc.allow) || searches.Load() != int32(movieMatchBoolInt(tc.allow)) {
					t.Fatalf("added=%v searches=%d", b.added, searches.Load())
				}
				stubs, _ := filepath.Glob(filepath.Join(dir, "*.mkv"))
				if len(stubs) != movieMatchBoolInt(tc.allow) {
					t.Fatalf("stubs=%v", stubs)
				}
				if !tc.allow && len(b.removed) != 0 {
					t.Fatal("availability deferral removed a torrent")
				}
				if !tc.enabled && (lookups.Load() != 0 || releases.Load() != 0) {
					t.Fatal("disabled policy fetched availability metadata")
				}
				if tc.retry {
					ready.Store(true)
					run()
					if len(b.added) != 1 || searches.Load() != 1 || releases.Load() != 2 {
						t.Fatalf("retry failed: added=%v searches=%d releases=%d", b.added, searches.Load(), releases.Load())
					}
				}
			})
		}
	}
}

func TestHomeReleaseReached(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, date string
		kind       int
		want       bool
	}{
		{"digital past", "2026-12-09T00:00:00.000Z", 4, true},
		{"physical past", "2026-12-09T00:00:00Z", 5, true},
		{"exact boundary", "2026-12-10T12:00:00Z", 4, true},
		{"one second future", "2026-12-10T12:00:01Z", 4, false},
		{"timezone elapsed", "2026-12-10T13:00:00+02:00", 4, true},
		{"timezone future", "2026-12-10T11:00:00-02:00", 4, false},
		{"date only today", "2026-12-10", 5, true},
		{"date only future", "2026-12-11", 5, false},
		{"premiere", "2020-01-01", 1, false},
		{"limited theatrical", "2020-01-01", 2, false},
		{"theatrical", "2020-01-01", 3, false},
		{"TV", "2020-01-01", 6, false},
		{"unknown type", "2020-01-01", 0, false},
		{"missing date", "", 4, false},
		{"invalid date", "2026-02-30", 4, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := homeReleaseReached([]tmdb.MovieReleaseDate{{Type: tc.kind, Date: tc.date}}, now); got != tc.want {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
	if homeReleaseReached(nil, now) {
		t.Fatal("missing dates accepted")
	}
	if !homeReleaseReached([]tmdb.MovieReleaseDate{{Type: 4, Date: "2999-01-01"}, {Type: 5, Date: "bad"}, {Type: 4, Date: "2020-01-01"}}, now) {
		t.Fatal("future or malformed entries hid an elapsed release")
	}
}
