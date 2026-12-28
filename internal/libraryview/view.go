// Package libraryview is the read-only Library section of the dashboard: what the library holds
// and what needs attention, built from the stubs, the SSD warm cache and the state database.
package libraryview

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"tiramisu/internal/catalog/tmdb"
	"tiramisu/internal/library"
	"tiramisu/internal/metadb"
	"tiramisu/internal/warmup"
)

// Same rule as the sync reapers (movie_go.go): failures spread over a day, not a bad evening.
const (
	deadFailures = 3
	deadSpan     = 24 * time.Hour

	errTTL       = 5 * time.Second  // a failed first build is not retried by every waiting request
	errBackoff   = 30 * time.Second // a failing rebuild behind a cached overview waits this long
	recentFilms  = 24
	recentShows  = 12
	recentAlbums = 12
	maxIssues    = 200
	cacheTTL     = 60 * time.Second
	newRelease   = 30 * 24 * time.Hour
)

// Source is what the view reads of the library (*library.Manager).
type Source interface {
	List(kind string) ([]library.Item, error)
	ListAudio(req library.AudioListRequest) (*library.AudioListResponse, error)
}

// DB is what the view reads of the state database (*metadb.DB).
type DB interface {
	MetadataFailures() ([]metadb.MetadataFailure, error)
	ListGoStormTorrentRefs() ([]metadb.TorrentRef, error)
	EpisodeGaps() ([]metadb.EpisodeGap, error) // uncapped, unlike the Library API's list
}

// Warm is what the view reads of the SSD warm cache (*warmup.DiskWarmupCache): the
// side-effect-free calls only, so looking never changes what eviction or Open will do.
type Warm interface {
	Peek(hash string, fileID int) (head int64, headReady, tailReady bool)
	PeekHead(hash string, fileID int, buf []byte) (int, error)
}

// Deps wires the view. Warm defaults to the process-wide warm cache; Now to time.Now.
type Deps struct {
	// Cache keeps TMDB person pages and Deezer related artists across restarts; nil keeps them
	// in memory only.
	Cache   Store
	Library Source
	DB      DB
	Warm    func() Warm
	Now     func() time.Time
	Logf    func(format string, args ...any)
	// MediaServer returns the configured server ("plex" or "jellyfin") and its URL, for the
	// drawer's link; nil or an empty URL hides it.
	MediaServer func() (kind, url string)
	// TMDBKey and PosterDir enable posters: fetched once from TMDB, kept in PosterDir.
	TMDBKey   func() string
	PosterDir string
	// Series actions. Remove is the Library API's removal; TV returns the TV sync job (its
	// Focus runs one show now, or after the sync in progress); TVHeld names the library master
	// holding the TV sync; BlacklistHash keeps one release out without blacklisting its title.
	Remove        func(context.Context, library.RemoveRequest) (*library.RemoveResponse, error)
	TV            func() any
	TVHeld        func() string
	BlacklistHash func(hash string) error
	// LocalChange refuses a local video change while the library comes from a master; nil allows.
	LocalChange func(kind string, add bool) error
}

// Readiness of a title: instant = head and tail on SSD, dead = the reaper's no-peers verdict.
const (
	Instant = "instant"
	Cold    = "cold"
	Dead    = "dead"
)

type Counts struct {
	Films    int `json:"films"`
	Series   int `json:"series"`
	Episodes int `json:"episodes"`
	Albums   int `json:"albums"`
	Artists  int `json:"artists"`
	Tracks   int `json:"tracks"`
	Instant  int `json:"instant"`
	Dead     int `json:"dead"`
}

type Film struct {
	Path     string   `json:"path"` // FUSE-relative, the id the page uses
	Title    string   `json:"title"`
	Year     string   `json:"year,omitempty"`
	Tags     []string `json:"tags"`
	Size     int64    `json:"size"`
	Hash     string   `json:"hash"`
	IMDB     string   `json:"imdb,omitempty"`
	AddedNS  int64    `json:"added_ns"`
	Ready    string   `json:"ready"`
	physical string
	fileIdx  int
}

// Season holds one state per episode, index 0 = E01: "disk" or "missing".
type Season struct {
	N        int      `json:"n"`
	Episodes []string `json:"episodes"`
}

type Show struct {
	Key       string   `json:"key"`
	Name      string   `json:"name"`
	Year      string   `json:"year,omitempty"`
	Seasons   []Season `json:"seasons"`
	Have      int      `json:"have"`
	Total     int      `json:"total"`
	UpdatedNS int64    `json:"updated_ns"`
	Ready     string   `json:"ready"`
}

type Album struct {
	Artist  string `json:"artist"`
	Album   string `json:"album"`
	Year    string `json:"year,omitempty"`
	Format  string `json:"format,omitempty"`
	Tracks  int    `json:"tracks"`
	Failing int    `json:"failing,omitempty"`
	AddedNS int64  `json:"added_ns"`
	New     bool   `json:"new,omitempty"`
}

// Issue is one line of "Needs attention". Action names what the page offers:
// "movies" or "tv" (run that sync), "" for none.
type Issue struct {
	Kind   string `json:"kind"` // dead, missing, failing
	Title  string `json:"title"`
	Sub    string `json:"sub"`
	Why    string `json:"why"`
	Path   string `json:"path,omitempty"`
	Action string `json:"action,omitempty"`
	IMDB   string `json:"imdb,omitempty"` // dead film: its poster

	updated int64
}

type Overview struct {
	Counts      Counts   `json:"counts"`
	Issues      []Issue  `json:"issues"`
	IssuesTotal int      `json:"issues_total"`
	Films       []Film   `json:"films"`
	Shows       []Show   `json:"shows"`
	Albums      []Album  `json:"albums"`
	Partial     []string `json:"partial,omitempty"` // sources that could not be read
	BuiltNS     int64    `json:"built_ns"`
}

// View builds the overview and keeps it for cacheTTL: a build walks every stub. Readers never
// wait for a rebuild while an overview exists: they get the previous one and one rebuild runs
// behind them.
type View struct {
	d Deps

	buildMu sync.Mutex // one build at a time

	mu       sync.Mutex // guards the fields below, never held during a build
	built    time.Time
	ov       *Overview
	idx      *index
	building bool
	err      error
	errAt    time.Time

	tmdb    func() (*tmdb.Client, error) // set once by Register; nil: no air dates
	airedMu sync.Mutex
	aired   map[string]airedEntry // by show and what it holds, for airedTTL
}

// index is every title of the last build, for the drawer and the full lists.
type index struct {
	films    map[string]Film
	all      []Film
	shows    []Show
	albums   []Album
	albumX   map[string]*albumExtra            // by albumKey, for the album drawer
	series   map[string]*seriesData            // by show folder
	failures map[string]metadb.MetadataFailure // by lowercase hash
	refs     map[string]metadb.TorrentRef      // by lowercase hash
}

func New(d Deps) *View {
	if d.Warm == nil {
		d.Warm = func() Warm {
			if warmup.DiskWarmup == nil {
				return nil
			}
			return warmup.DiskWarmup
		}
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Logf == nil {
		d.Logf = func(string, ...any) {}
	}
	return &View{d: d}
}

// Overview returns the cached overview; a stale one is returned at once while one rebuild
// runs behind it.
func (v *View) Overview() (*Overview, error) { return v.get(false) }

// Fresh returns a build that began after the call (the page asks for it after an action);
// concurrent callers share one. Only they wait: other readers keep getting the cached overview.
func (v *View) Fresh() (*Overview, error) { return v.get(true) }

func (v *View) get(force bool) (*Overview, error) {
	start := v.d.Now()
	v.mu.Lock()
	ov := v.ov
	if ov != nil && !force {
		if start.Sub(v.built) >= cacheTTL && !v.building && !(v.err != nil && start.Sub(v.errAt) < errBackoff) {
			v.building = true
			go v.refresh(v.built)
		}
		v.mu.Unlock()
		return ov, nil
	}
	if ov == nil && v.err != nil && start.Sub(v.errAt) < errTTL {
		err := v.err
		v.mu.Unlock()
		return nil, err
	}
	v.mu.Unlock()

	v.buildMu.Lock()
	defer v.buildMu.Unlock()
	v.mu.Lock()
	switch {
	case v.ov != nil && !v.built.Before(start): // a build that began after this request
		ov := v.ov
		v.mu.Unlock()
		return ov, nil
	case v.ov == nil && v.err != nil && !v.errAt.Before(start): // the build this caller queued behind failed
		err := v.err
		v.mu.Unlock()
		return nil, err
	}
	v.mu.Unlock()
	return v.store(force)
}

// refresh rebuilds behind readers, unless a build began since prev (a Fresh call did it).
func (v *View) refresh(prev time.Time) {
	v.buildMu.Lock()
	defer v.buildMu.Unlock()
	v.mu.Lock()
	again := !v.built.After(prev)
	v.mu.Unlock()
	if again {
		v.store(false)
	}
	v.mu.Lock()
	v.building = false
	v.mu.Unlock()
}

// store builds under buildMu and publishes. built is when the build began: a read that must see
// a change (Fresh after a removal) accepts only a build that began after it. A failed rebuild
// keeps the previous overview, except for a forced read, which must not pass old data off as new.
func (v *View) store(force bool) (*Overview, error) {
	began := v.d.Now()
	ov, idx, err := v.build()
	v.mu.Lock()
	defer v.mu.Unlock()
	if err != nil {
		v.d.Logf("[Library] WARNING: build: %v", err)
		v.err, v.errAt = err, v.d.Now()
		if v.ov != nil && !force {
			return v.ov, nil
		}
		return nil, err
	}
	v.ov, v.idx, v.built, v.err = ov, idx, began, nil
	return ov, nil
}

var errNoLibrary = errors.New("the library is not available")

func (v *View) dbOK() bool {
	if v.d.DB == nil {
		return false
	}
	if p, ok := v.d.DB.(*metadb.DB); ok && p == nil {
		return false
	}
	return true
}

func (v *View) build() (*Overview, *index, error) {
	if v.d.Library == nil {
		return nil, nil, errNoLibrary
	}
	now := v.d.Now()
	ov := &Overview{BuiltNS: now.UnixNano(), Issues: []Issue{}, Films: []Film{}, Shows: []Show{}, Albums: []Album{}}

	failures := map[string]metadb.MetadataFailure{}
	if !v.dbOK() {
		ov.Partial = append(ov.Partial, "state database")
	} else {
		if fs, err := v.d.DB.MetadataFailures(); err != nil {
			v.d.Logf("[Library] WARNING: cannot read metadata failures: %v", err)
			ov.Partial = append(ov.Partial, "failures")
		} else {
			for _, f := range fs {
				failures[strings.ToLower(f.Hash)] = f
			}
		}
	}
	refs := map[string]metadb.TorrentRef{}
	if v.dbOK() {
		if rs, err := v.d.DB.ListGoStormTorrentRefs(); err == nil {
			for _, r := range rs {
				refs[strings.ToLower(r.Hash)] = r
			}
		}
	}
	warm := v.d.Warm()
	ready := func(hash string, idx int) string {
		if f, ok := failures[strings.ToLower(hash)]; ok && isDead(f) {
			return Dead
		}
		if warm != nil && hash != "" {
			if _, head, tail := warm.Peek(hash, idx); head && tail {
				return Instant
			}
		}
		return Cold
	}

	// Films
	items, err := v.d.Library.List("movie")
	if err != nil {
		return nil, nil, fmt.Errorf("movies: %w", err)
	}
	films := make(map[string]Film, len(items))
	all := make([]Film, 0, len(items))
	var deadFilms []Film
	for _, it := range items {
		title, year, tags := filmName(filepath.Base(it.Path))
		f := Film{Path: it.FusePath, Title: title, Year: year, Tags: tags, Size: it.Size, Hash: it.Hash,
			IMDB: it.IMDB, AddedNS: mtimeNS(it.Path), Ready: ready(it.Hash, it.FileIndex), physical: it.Path, fileIdx: it.FileIndex}
		if f.Tags == nil {
			f.Tags = []string{}
		}
		films[f.Path] = f
		all = append(all, f)
		switch f.Ready {
		case Instant:
			ov.Counts.Instant++
		case Dead:
			ov.Counts.Dead++
			deadFilms = append(deadFilms, f)
		}
	}
	ov.Counts.Films = len(all)
	sort.Slice(all, func(i, j int) bool { return newer(all[i].AddedNS, all[j].AddedNS, all[i].Path, all[j].Path) })
	ov.Films = all[:min(len(all), recentFilms)]

	for _, f := range deadFilms {
		fl := failures[strings.ToLower(f.Hash)]
		ov.Issues = append(ov.Issues, Issue{Kind: "dead", Title: f.Title, Sub: join(f.Year, first(f.Tags), gb(f.Size)),
			Why:  fmt.Sprintf("No peers: %d failed checks since %s", fl.Count, time.Unix(fl.First, 0).Format("2 Jan")),
			Path: f.Path, Action: "movies", IMDB: f.IMDB})
	}

	// Series
	eps, err := v.d.Library.List("tv")
	if err != nil {
		return nil, nil, fmt.Errorf("tv: %w", err)
	}
	type showAcc struct {
		Show
		eps      map[int]map[int]bool
		removed  map[int]map[int]bool
		latest   string
		latestIx int
		items    []library.Item
	}
	shows := map[string]*showAcc{}
	get := func(key, name, year string) *showAcc {
		s := shows[key]
		if s == nil {
			s = &showAcc{Show: Show{Key: key, Name: name, Year: year}, eps: map[int]map[int]bool{}, removed: map[int]map[int]bool{}}
			shows[key] = s
		}
		return s
	}
	for _, it := range eps {
		key, name, year := showFromFuse(it.FusePath)
		if key == "" {
			continue
		}
		ov.Counts.Episodes++
		s := get(key, name, year)
		s.items = append(s.items, it)
		if m := mtimeNS(it.Path); m > s.UpdatedNS || s.latest == "" {
			s.UpdatedNS, s.latest, s.latestIx = max(m, s.UpdatedNS), it.Hash, it.FileIndex
		}
		if it.Episode <= 0 {
			continue // specials (E00) count, but have no place in a season strip
		}
		n := seasonOf(it.FusePath, it.Season)
		if s.eps[n] == nil {
			s.eps[n] = map[int]bool{}
		}
		s.eps[n][it.Episode] = true
	}
	var gaps []metadb.EpisodeGap
	if v.dbOK() {
		if gaps, err = v.d.DB.EpisodeGaps(); err != nil {
			v.d.Logf("[Library] WARNING: cannot read episode gaps: %v", err)
			ov.Partial = append(ov.Partial, "gaps")
		}
	}
	{
		for _, g := range gaps {
			key := showKeyFromPhysical(g.FilePath)
			s := shows[key]
			if s == nil {
				continue // a show with no episode left is not in the library any more
			}
			season, ep := library.ParseSeasonEpisode(filepath.Base(g.FilePath))
			if ep <= 0 {
				continue
			}
			if season <= 0 {
				season = g.Season
			}
			if s.removed[season] == nil {
				s.removed[season] = map[int]bool{}
			}
			s.removed[season][ep] = true
		}
	}
	allShows := make([]Show, 0, len(shows))
	series := make(map[string]*seriesData, len(shows))
	var missingIssues []Issue
	for _, s := range shows {
		var seasons []int
		for n := range s.eps {
			seasons = append(seasons, n)
		}
		for n := range s.removed {
			if s.eps[n] == nil {
				seasons = append(seasons, n)
			}
		}
		sort.Ints(seasons)
		var holes, dead, hit []string
		hitHave, hitTotal := 0, 0
		for _, n := range seasons {
			missing0 := len(holes) + len(dead)
			have0 := s.Have
			top := 0
			for e := range s.eps[n] {
				top = max(top, e)
			}
			for e := range s.removed[n] {
				top = max(top, e)
			}
			states := make([]string, top)
			for e := 1; e <= top; e++ {
				if s.eps[n][e] {
					states[e-1] = "disk"
					s.Have++
					continue
				}
				states[e-1] = "missing"
				code := fmt.Sprintf("S%02dE%02d", n, e)
				if s.removed[n][e] {
					dead = append(dead, code)
				} else {
					holes = append(holes, code)
				}
			}
			s.Total += top
			s.Seasons = append(s.Seasons, Season{N: n, Episodes: states})
			if len(holes)+len(dead) > missing0 { // the issue line counts only the seasons with holes
				hit = append(hit, fmt.Sprintf("S%02d", n))
				hitHave += s.Have - have0
				hitTotal += top
			}
		}
		s.Ready = ready(s.latest, s.latestIx)
		if s.Seasons == nil {
			s.Seasons = []Season{}
		}
		allShows = append(allShows, s.Show)
		sd := &seriesData{Show: s.Show, items: s.items, holes: holes, dead: dead}
		series[s.Key] = sd
		if len(holes)+len(dead) > 0 {
			var why []string
			if len(dead) > 0 {
				why = append(why, ranges(dead)+" removed: no peers, waiting for a new release")
			}
			if len(holes) > 0 {
				why = append(why, ranges(holes)+" missing between episodes on disk")
			}
			sd.why = strings.Join(why, " · ")
			missingIssues = append(missingIssues, Issue{Kind: "missing", Title: s.Name,
				Sub: fmt.Sprintf("%s · %d of %d episodes", seasonList(hit), hitHave, hitTotal), Why: strings.Join(why, " · "), Path: s.Key, Action: "series", updated: s.UpdatedNS})
		}
	}
	ov.Counts.Series = len(allShows)
	sort.Slice(allShows, func(i, j int) bool {
		return newer(allShows[i].UpdatedNS, allShows[j].UpdatedNS, allShows[i].Key, allShows[j].Key)
	})
	ov.Shows = allShows[:min(len(allShows), recentShows)]
	// Recently updated shows first: an old hole matters less than one the sync just left.
	sort.Slice(missingIssues, func(i, j int) bool {
		return newer(missingIssues[i].updated, missingIssues[j].updated, missingIssues[i].Path, missingIssues[j].Path)
	})
	ov.Issues = append(ov.Issues, missingIssues...)

	// Music
	albums, albumX, tracks, artists, err := v.music(now)
	if err != nil {
		v.d.Logf("[Library] WARNING: cannot list music: %v", err)
		ov.Partial = append(ov.Partial, "music")
	}
	ov.Counts.Tracks, ov.Counts.Albums, ov.Counts.Artists = tracks, len(albums), artists
	for _, a := range albums {
		if a.Failing > 0 {
			why := "No peers send data"
			if x := albumX[albumKey(a.Artist, a.Album)]; x != nil {
				n := x.failChecks()
				why = fmt.Sprintf("No peers send data: %d failed check%s", n, map[bool]string{true: "", false: "s"}[n == 1])
				if x.firstFail > 0 {
					why += " since " + time.Unix(0, x.firstFail).Format("2 Jan")
				}
			}
			if a.Failing < a.Tracks {
				why += fmt.Sprintf(" · %d of %d tracks", a.Failing, a.Tracks)
			}
			ov.Issues = append(ov.Issues, Issue{Kind: "failing", Title: a.Album, Sub: a.Artist, Why: why})
		}
	}
	ov.Albums = albums[:min(len(albums), recentAlbums)]

	ov.IssuesTotal = len(ov.Issues)
	ov.Issues = ov.Issues[:min(len(ov.Issues), maxIssues)]
	return ov, &index{films: films, all: all, shows: allShows, albums: albums, albumX: albumX, failures: failures, refs: refs, series: series}, nil
}

// music pages through the whole music section and groups tracks into albums, newest first.
// albumExtra is what the album drawer adds to an album's row.
type albumExtra struct {
	folder    string // section-relative "Artist/Album", the prefix a removal takes (no trailing slash)
	source    string // the release's folder in the torrent
	size      int64
	hashes    map[string]bool
	fails     map[string]int64 // failed checks per torrent: every track of one carries its count
	firstFail int64
	lastFail  int64
}

func (x *albumExtra) failChecks() (n int64) {
	for _, c := range x.fails {
		n += c
	}
	return n
}

func albumKey(artist, album string) string { return artist + "\x00" + album }

func (v *View) music(now time.Time) ([]Album, map[string]*albumExtra, int, int, error) {
	byKey := map[string]*Album{}
	extra := map[string]*albumExtra{}
	artists := map[string]bool{}
	tracks := 0
	cursor := ""
	for {
		page, err := v.d.Library.ListAudio(library.AudioListRequest{Type: "music", Limit: 999, Cursor: cursor, WithFailures: true})
		if err != nil {
			return nil, nil, 0, 0, err
		}
		for _, it := range page.Items {
			artist, album, year, format := albumMeta(it.Path, it.SourcePath)
			if album == "" {
				continue
			}
			tracks++
			artists[artist] = true
			k := albumKey(artist, album)
			a := byKey[k]
			if a == nil {
				a = &Album{Artist: artist, Album: album, Year: year, Format: format}
				byKey[k] = a
				extra[k] = &albumExtra{folder: artist + "/" + album, hashes: map[string]bool{}, fails: map[string]int64{},
					source: strings.Split(filepath.ToSlash(it.SourcePath), "/")[0]}
			}
			x := extra[k]
			x.size += it.Size
			if it.Hash != "" {
				x.hashes[strings.ToLower(it.Hash)] = true
			}
			if it.FailCount > 0 {
				x.fails[strings.ToLower(it.Hash)] = it.FailCount
				if x.firstFail == 0 || it.FirstFailNS < x.firstFail {
					x.firstFail = it.FirstFailNS
				}
				x.lastFail = max(x.lastFail, it.LastFailNS)
			}
			a.Tracks++
			a.AddedNS = max(a.AddedNS, it.MtimeNS)
			if it.FailCount > 0 {
				a.Failing++
			}
		}
		if page.NextCursor == "" || page.NextCursor == cursor || len(page.Items) == 0 {
			break
		}
		cursor = page.NextCursor
	}
	out := make([]Album, 0, len(byKey))
	thisYear := now.Format("2006")
	for _, a := range byKey {
		a.New = a.Year == thisYear && now.Sub(time.Unix(0, a.AddedNS)) <= newRelease
		out = append(out, *a)
	}
	sort.Slice(out, func(i, j int) bool {
		return newer(out[i].AddedNS, out[j].AddedNS, out[i].Artist+out[i].Album, out[j].Artist+out[j].Album)
	})
	return out, extra, tracks, len(artists), nil
}

func isDead(f metadb.MetadataFailure) bool {
	return f.Count >= deadFailures && f.Last-f.First >= int64(deadSpan.Seconds())
}

func newer(a, b int64, ka, kb string) bool {
	if a != b {
		return a > b
	}
	return ka < kb
}

func mtimeNS(path string) int64 {
	if fi, err := os.Stat(path); err == nil {
		return fi.ModTime().UnixNano()
	}
	return 0
}

// showKeyFromPhysical reads the show folder out of a physical .../tv/<Show>/Season.NN/<file>.
func showKeyFromPhysical(path string) string {
	parts := strings.Split(filepath.ToSlash(path), "/")
	for i := len(parts) - 1; i >= 0; i-- {
		if parts[i] == "tv" && i+1 < len(parts) {
			return parts[i+1]
		}
	}
	return ""
}

// ranges folds S01E09 S01E10 S01E11 into S01E09–E11; different seasons stay apart.
func ranges(codes []string) string {
	type ep struct{ s, e int }
	eps := make([]ep, 0, len(codes))
	for _, c := range codes {
		var x ep
		fmt.Sscanf(c, "S%dE%d", &x.s, &x.e)
		eps = append(eps, x)
	}
	sort.Slice(eps, func(i, j int) bool { return eps[i].s < eps[j].s || eps[i].s == eps[j].s && eps[i].e < eps[j].e })
	var out []string
	for i := 0; i < len(eps); {
		j := i
		for j+1 < len(eps) && eps[j+1].s == eps[i].s && eps[j+1].e == eps[j].e+1 {
			j++
		}
		r := fmt.Sprintf("S%02dE%02d", eps[i].s, eps[i].e)
		if j > i {
			r += fmt.Sprintf("–E%02d", eps[j].e)
		}
		out = append(out, r)
		i = j + 1
	}
	if len(out) > 4 {
		return strings.Join(out[:3], ", ") + fmt.Sprintf(" and %d more", len(out)-3)
	}
	return strings.Join(out, ", ")
}

// seasonList names the seasons an issue is about: S01, S01, S03, or S01–S07 past three.
func seasonList(ss []string) string {
	if len(ss) <= 3 {
		return strings.Join(ss, ", ")
	}
	return ss[0] + "–" + ss[len(ss)-1]
}

func join(parts ...string) string {
	var out []string
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, " · ")
}

func first(s []string) string {
	if len(s) == 0 {
		return ""
	}
	return s[0]
}

func gb(n int64) string {
	if n <= 0 {
		return ""
	}
	return fmt.Sprintf("%.1f GB", float64(n)/1e9)
}
