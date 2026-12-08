package engines

import (
	"bytes"
	"context"
	"encoding/json"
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

	"tiramisu/internal/catalog/tmdb"
	"tiramisu/internal/config"
)

// Incident-shaped fixtures use fictional titles, release groups, and identifiers.
func TestMovieFilenameEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, file       string
		titles           []string
		year             int
		match, decidable bool
	}{
		{"same-year franchise mismatch", "Sentinels.Last.Stand.Encore.2026.ITA.ENG.2160p.STUDIO.WEB-DL.DDP.5.1.DV.HDR.H.265-GROUP.mkv", []string{"Sentinels: Reckoning"}, 2026, false, true},
		{"earlier installment mismatch", "Aridia Part One (2021).mkv", []string{"Aridia: Part Three"}, 2026, false, true},
		{"correct", "Aridia.Part.Two.2024.2160p.WEB-DL.DDP5.1.H.265-GROUP.mkv", []string{"Aridia: Part Two"}, 2024, true, true},
		{"unqualified original title is ambiguous", "Aridia.Part.Two.2024.2160p.mkv", []string{"Aridia"}, 2024, true, false},
		{"missing installment is ambiguous", "Aridia.2024.2160p.mkv", []string{"Aridia: Part Two"}, 2024, true, false},
		{"remake year", "Aridia.1984.1080p.BluRay.x264.mkv", []string{"Aridia"}, 2021, false, true},
		{"localized", "Le.Fabuleux.Destin.d.Amelie.Poulain.2001.1080p.mkv", []string{"Amélie", "Le Fabuleux Destin d'Amélie Poulain"}, 2001, true, true},
		{"original", "Sen.to.Chihiro.no.Kamikakushi.2001.1080p.mkv", []string{"Spirited Away", "Sen to Chihiro no Kamikakushi"}, 2001, true, true},
		{"accent", "Amelie.2001.1080p.mkv", []string{"Amélie"}, 2001, true, true},
		{"edition", "Alien.Directors.Cut.1979.1080p.mkv", []string{"Alien"}, 1979, true, true},
		{"numeric title", "1917.2019.2160p.mkv", []string{"1917"}, 2019, true, true},
		{"numeric suffix", "Blade.Runner.2049.2017.2160p.mkv", []string{"Blade Runner 2049"}, 2017, true, true},
		{"numeric suffix without year", "Blade.Runner.2049.2160p.mkv", []string{"Blade Runner 2049"}, 2017, true, true},
		{"numeric title without year", "1917.mkv", []string{"1917"}, 2019, true, true},
		{"adjacent local year", "Movie.Title.2020.1080p.mkv", []string{"Movie Title"}, 2021, true, true},
		{"missing file year", "Aridia.2160p.BluRay.mkv", []string{"Aridia"}, 2021, true, true},
		{"missing expected year", "Aridia.1984.1080p.mkv", []string{"Aridia"}, 0, true, true},
		{"generic file", "Aridia.2021/movie.mkv", []string{"Aridia"}, 2021, true, false},
		{"numeric file", "Aridia.2021/00001.mkv", []string{"Aridia"}, 2021, true, false},
		{"hash file", "cccccccccccccccccccccccccccccccccccccccc.mkv", []string{"Aridia"}, 2021, true, false},
		{"unbounded opaque file", "xZqRbTkLp.mkv", []string{"Aridia"}, 2021, true, false},
		{"missing titles", "Aridia.1984.1080p.mkv", nil, 2021, true, false},
		{"parent cannot identify unrelated basename", "Aridia.2021/Other.Movie.2021.2160p.mkv", []string{"Aridia"}, 2021, true, false},
		{"windows path", `Aridia.2021\Other.Movie.2021.2160p.mkv`, []string{"Aridia"}, 2021, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			match, decidable := fileMatchesMovie(tc.file, tc.titles, tc.year)
			if match != tc.match || decidable != tc.decidable {
				t.Fatalf("got (%v,%v), want (%v,%v)", match, decidable, tc.match, tc.decidable)
			}
		})
	}
}

const movieMatchHash = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
const movieMatchFallbackHash = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

type movieMatchBackend struct {
	files          map[string][]FileStat
	added, removed []string
	infoErrors     map[string]error
	addErrors      map[string]error
	onInfo         func()
}

func (b *movieMatchBackend) Add(_ context.Context, magnet, _ string) (string, bool, error) {
	hash := magnetHash.FindStringSubmatch(magnet)[1]
	b.added = append(b.added, hash)
	return hash, b.addErrors[hash] == nil, b.addErrors[hash]
}
func (b *movieMatchBackend) AddTorrentFile(context.Context, []byte, string) (string, error) {
	return "", fmt.Errorf("unexpected torrent upload")
}
func (b *movieMatchBackend) Info(_ context.Context, hash string) (*TorrentStats, error) {
	if b.onInfo != nil {
		b.onInfo()
	}
	return &TorrentStats{FileStats: b.files[hash]}, b.infoErrors[hash]
}
func (b *movieMatchBackend) Remove(_ context.Context, hash string) error {
	b.removed = append(b.removed, hash)
	return nil
}
func (b *movieMatchBackend) Refs(context.Context) ([]TorrentRef, error) { return nil, nil }
func (b *movieMatchBackend) Hydrated(context.Context) ([]string, error) { return nil, nil }

type movieMatchFixture struct {
	url              string
	lookups, aliases atomic.Int32
}

func newMovieMatchFixture(t *testing.T, metadataStatus, aliasStatus int, fallback bool, onLookup ...func()) *movieMatchFixture {
	t.Helper()
	f := &movieMatchFixture{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/find/"):
			f.lookups.Add(1)
			for _, hook := range onLookup {
				hook()
			}
			w.WriteHeader(metadataStatus)
			if metadataStatus == 200 {
				fmt.Fprint(w, `{"movie_results":[{"id":1,"title":"Aridia: Part Three","original_title":"Aridia: Part Three","release_date":"2026-12-18"}]}`)
			}
		case r.URL.Path == "/movie/1/alternative_titles":
			f.aliases.Add(1)
			w.WriteHeader(aliasStatus)
			if aliasStatus == 200 {
				fmt.Fprint(w, `{"titles":[{"title":"Aridia: Prophecy"}]}`)
			}
		case strings.Contains(r.URL.Path, "/stream/"):
			// Deliberately untrustworthy listing: only the selected filename is evidence.
			streams := []map[string]string{{"name": "Torrentio 4K", "title": "Aridia.Part.Three.2026.2160p.DV\n👤 50\n💾 12 GB", "infoHash": movieMatchHash}}
			if fallback {
				streams = append(streams, map[string]string{"name": "Torrentio 4K", "title": "Aridia.Part.Three.2026.2160p\n👤 50\n💾 12 GB", "infoHash": movieMatchFallbackHash})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"streams": streams})
		default:
			w.WriteHeader(404)
		}
	}))
	f.url = server.URL
	old := tmdb.SetBaseURLForTest(server.URL)
	t.Cleanup(func() { tmdb.SetBaseURLForTest(old); server.Close() })
	return f
}

func TestMovieFilenameGateBeforeStubCreation(t *testing.T) {
	for _, tc := range []struct {
		name, mode, file    string
		status, aliasStatus int
		fallback, created   bool
		expectedHash        string
	}{
		{"default retains legacy", "", "Aridia Part One (2021).mkv", 200, 200, false, true, movieMatchHash},
		{"off", "off", "Aridia Part One (2021).mkv", 200, 200, false, true, movieMatchHash},
		{"report retains legacy", "report", "Aridia Part One (2021).mkv", 200, 200, false, true, movieMatchHash},
		{"enforce rejects", "enforce", "Aridia Part One (2021).mkv", 200, 200, false, false, ""},
		{"tries next release", "enforce", "Aridia Part One (2021).mkv", 200, 200, true, true, movieMatchFallbackHash},
		{"undecidable accepted", "enforce", "00001.mkv", 200, 200, false, true, movieMatchHash},
		{"alias accepted", "enforce", "Aridia.Prophecy.2026.2160p.mkv", 200, 200, false, true, movieMatchHash},
		{"metadata failure accepted", "enforce", "Aridia Part One (2021).mkv", 404, 200, false, true, movieMatchHash},
		{"alias failure accepted", "enforce", "Aridia Part One (2021).mkv", 200, 404, false, true, movieMatchHash},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMovieMatchFixture(t, tc.status, tc.aliasStatus, tc.fallback)
			b := &movieMatchBackend{files: map[string][]FileStat{
				movieMatchHash:         {{ID: 1, Path: tc.file, Length: 12 << 30}, {ID: 2, Path: "Aridia.Part.Three.2026.mkv", Length: 11 << 30}},
				movieMatchFallbackHash: {{ID: 1, Path: "Aridia.Prophecy.2026.2160p.mkv", Length: 12 << 30}},
			}}
			dir := t.TempDir()
			e := NewMovieGoEngine(MovieEngineConfig{Torrents: b, GoStormURL: "http://test", TorrentioURL: f.url, MoviesDir: dir, StateDir: t.TempDir(), LogsDir: t.TempDir(), Weights: config.DefaultMovieWeights(), MovieFilenameCheck: tc.mode})
			var logs bytes.Buffer
			e.logger = log.New(&logs, "", 0)
			got := e.evaluateTitle(context.Background(), "tt0000001", "Aridia: Part Three", "2026-12-18", 2026, movieFile{}, map[string]bool{})
			if got != tc.created {
				t.Fatalf("created=%v want %v; %s", got, tc.created, logs.String())
			}
			stubs, _ := filepath.Glob(filepath.Join(dir, "*.mkv"))
			if len(stubs) != movieMatchBoolInt(tc.created) {
				t.Fatalf("stubs=%v", stubs)
			}
			if tc.created {
				data, _ := os.ReadFile(stubs[0])
				var stub struct {
					URL string `json:"url"`
				}
				_ = json.Unmarshal(data, &stub)
				if !strings.Contains(stub.URL, tc.expectedHash) {
					t.Fatalf("wrong candidate selected: %s", stub.URL)
				}
			}
			wantLookups := int32(1)
			if tc.mode == "" || tc.mode == "off" {
				wantLookups = 0
			}
			if f.lookups.Load() != wantLookups {
				t.Fatalf("lookups=%d want %d", f.lookups.Load(), wantLookups)
			}
			if tc.mode == "report" && !strings.Contains(logs.String(), "[MovieMatch] mode=report") {
				t.Fatal("report did not log contradiction")
			}
			if len(e.noMKVCache) != 0 || len(e.blacklist.Hashes) != 0 {
				t.Fatal("filename mismatch poisoned a hash cache or blacklist")
			}
			if tc.mode != "enforce" && len(b.removed) > 0 {
				t.Fatal("report/off removed candidate")
			}
		})
	}
}

func movieMatchBoolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

type movieMatchTransport struct {
	destination *url.URL
	base        http.RoundTripper
}

func (r movieMatchTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.URL.Scheme = r.destination.Scheme
	clone.URL.Host = r.destination.Host
	return r.base.RoundTrip(clone)
}

func TestWatchlistUsesMovieFilenameGate(t *testing.T) {
	for _, mode := range []string{"", "report", "enforce"} {
		t.Run(mode, func(t *testing.T) {
			f := newMovieMatchFixture(t, 200, 200, false)
			watchlist := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{"type":"movie","title":"Aridia: Part Three","year":2026,"Guid":[{"id":"imdb://tt0000001"}]}]}}`)
			}))
			defer watchlist.Close()
			u, _ := url.Parse(watchlist.URL)
			b := &movieMatchBackend{files: map[string][]FileStat{movieMatchHash: {{ID: 1, Path: "Aridia Part One (2021).mkv", Length: 12 << 30}}}}
			dir := t.TempDir()
			e := NewWatchlistGoEngine(WatchlistConfig{Torrents: b, GoStormURL: "http://test", TorrentioURL: f.url, MoviesDir: dir, LogsDir: t.TempDir(), Weights: config.DefaultMovieWeights(), MovieFilenameCheck: mode})
			e.logger = log.New(io.Discard, "", 0)
			e.httpClient = &http.Client{Transport: movieMatchTransport{u, http.DefaultTransport}}
			if err := e.Run(context.Background()); err != nil {
				t.Fatal(err)
			}
			stubs, _ := filepath.Glob(filepath.Join(dir, "*.mkv"))
			if len(stubs) != movieMatchBoolInt(mode != "enforce") {
				t.Fatalf("mode=%s stubs=%v", mode, stubs)
			}
		})
	}
}

func TestMovieMismatchReapsExistingDeadStub(t *testing.T) {
	f := newMovieMatchFixture(t, 200, 200, false)
	b := &movieMatchBackend{files: map[string][]FileStat{movieMatchHash: {{ID: 1, Path: "Aridia Part One (2021).mkv", Length: 12 << 30}}}}
	dir := t.TempDir()
	old := filepath.Join(dir, "existing.mkv")
	if err := os.WriteFile(old, []byte("existing"), 0600); err != nil {
		t.Fatal(err)
	}
	e := NewMovieGoEngine(MovieEngineConfig{Torrents: b, GoStormURL: "http://test", TorrentioURL: f.url, MoviesDir: dir, StateDir: t.TempDir(), LogsDir: t.TempDir(), Weights: config.DefaultMovieWeights(), MovieFilenameCheck: "enforce"})
	e.deadTitles["tt0000001"] = true
	e.evaluateTitle(context.Background(), "tt0000001", "Aridia: Part Three", "2026-12-18", 2026, movieFile{path: old, hash: movieMatchFallbackHash}, map[string]bool{})
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("dead stub was not removed: %v", err)
	}
	if e.deadTitles["tt0000001"] {
		t.Fatal("removed stub still flagged dead")
	}
	if len(b.removed) != 2 || b.removed[0] != movieMatchHash || b.removed[1] != movieMatchFallbackHash {
		t.Fatalf("removed=%v", b.removed)
	}
	if e.recheckCache["tt0000001"].Reason != "filename_mismatch" {
		t.Fatal("missing title-scoped filename cooldown")
	}
}

func TestMovieFilenameGateUsesGuardedRelease(t *testing.T) {
	f := newMovieMatchFixture(t, 200, 200, false)
	b := &movieMatchBackend{files: map[string][]FileStat{movieMatchHash: {{ID: 1, Path: "Aridia Part One (2021).mkv", Length: 12 << 30}}}}
	calls := 0
	e := NewMovieGoEngine(MovieEngineConfig{Torrents: b, GoStormURL: "http://test", TorrentioURL: f.url, MoviesDir: t.TempDir(), StateDir: t.TempDir(), LogsDir: t.TempDir(), Weights: config.DefaultMovieWeights(), MovieFilenameCheck: "enforce", Release: func(_ context.Context, hash string) (bool, error) {
		calls++
		if hash != movieMatchHash {
			t.Errorf("release hash=%s", hash)
		}
		return false, nil // another library projection still owns this torrent
	}})
	if e.evaluateTitle(context.Background(), "tt0000001", "Aridia: Part Three", "2026-12-18", 2026, movieFile{}, map[string]bool{}) {
		t.Fatal("contradictory release added")
	}
	if calls != 1 || len(b.removed) != 0 {
		t.Fatalf("release calls=%d direct removals=%v", calls, b.removed)
	}
}

func TestMovieFilenameCheckCancellation(t *testing.T) {
	f := newMovieMatchFixture(t, 200, 200, false)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, mode := range []string{"off", "report", "enforce"} {
		v := movieFilenameValidator{mode: mode, imdb: "tt0000001", client: tmdb.NewClient(""), logger: log.New(io.Discard, "", 0)}
		if !v.allows(ctx, "Aridia Part One (2021).mkv", "release", movieMatchHash) {
			t.Fatalf("%s classified cancellation as a filename contradiction", mode)
		}
	}
	if f.lookups.Load() != 0 {
		t.Fatal("cancelled check contacted TMDB")
	}
}

func TestMovieFilenameRegressions(t *testing.T) {
	for _, tc := range []struct{ title, imdb, file string }{
		{"Sentinels: Reckoning", "tt0000002", "Sentinels.Last.Stand.Encore.2026.ITA.ENG.2160p.STUDIO.WEB-DL.DDP.5.1.DV.HDR.H.265-GROUP.mkv"},
		{"Aridia: Part Three", "tt0000001", "Aridia Part One (2021).mkv"},
	} {
		t.Run(tc.title, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasPrefix(r.URL.Path, "/find/"):
					_ = json.NewEncoder(w).Encode(map[string]any{"movie_results": []any{map[string]any{"id": 1, "title": tc.title, "original_title": tc.title, "release_date": "2026-12-18"}}})
				case r.URL.Path == "/movie/1/alternative_titles":
					fmt.Fprint(w, `{"titles":[]}`)
				default:
					_ = json.NewEncoder(w).Encode(map[string]any{"streams": []any{map[string]string{"name": "Torrentio 4K", "title": tc.title + ".2026.2160p\n👤 50\n💾 12 GB", "infoHash": movieMatchHash}}})
				}
			}))
			defer server.Close()
			old := tmdb.SetBaseURLForTest(server.URL)
			defer tmdb.SetBaseURLForTest(old)
			b := &movieMatchBackend{files: map[string][]FileStat{movieMatchHash: {{ID: 1, Path: tc.file, Length: 12 << 30}}}}
			dir := t.TempDir()
			e := NewMovieGoEngine(MovieEngineConfig{Torrents: b, GoStormURL: "http://test", TorrentioURL: server.URL, MoviesDir: dir, StateDir: t.TempDir(), LogsDir: t.TempDir(), Weights: config.DefaultMovieWeights(), MovieFilenameCheck: "enforce"})
			if e.evaluateTitle(context.Background(), tc.imdb, tc.title, "2026-12-18", 2026, movieFile{}, map[string]bool{}) {
				t.Fatal("exposed contradictory synthetic filename")
			}
			stubs, _ := filepath.Glob(filepath.Join(dir, "*.mkv"))
			if len(stubs) != 0 {
				t.Fatalf("stubs=%v", stubs)
			}
		})
	}
}
