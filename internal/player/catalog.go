package player

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"tiramisu/internal/library"
	"tiramisu/internal/libraryview"
	"tiramisu/internal/metadb"
)

const (
	catalogTTL  = 30 * time.Second // a build walks and reads every stub
	missRefresh = 5 * time.Second  // a Lookup miss rebuilds at most this often
	errRetry    = 5 * time.Second  // a failed build is not retried by every request
)

// CatalogDeps feeds NewCatalog. Episodes and Failures may be nil (no state database).
type CatalogDeps struct {
	List     func(kind string) ([]library.Item, error) // (*library.Manager).List
	Episodes func() ([]metadb.EpisodeEntry, error)     // (*metadb.DB).AllEpisodes, for show_imdb
	Failures func() ([]metadb.MetadataFailure, error)  // (*metadb.DB).MetadataFailures, for ready
	Now      func() time.Time
	Logf     func(format string, args ...any)
}

type snapshot struct {
	built  time.Time // when the build began
	titles []Title
	byPath map[string]int
	stubs  map[string]string
}

// catalog keeps the last build and serves it without waiting: past catalogTTL one rebuild
// runs behind the readers. The file endpoint calls Lookup on every range request.
type catalog struct {
	d       CatalogDeps
	buildMu sync.Mutex // one build at a time

	mu         sync.Mutex // guards the fields below, never held during a build
	snap       *snapshot
	refreshing bool
	errAt      time.Time
	bg         sync.WaitGroup
}

// NewCatalog builds the player's view of the library from the stubs on disk.
func NewCatalog(d CatalogDeps) Catalog { return newCatalog(d) }

func newCatalog(d CatalogDeps) *catalog {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Logf == nil {
		d.Logf = func(string, ...any) {}
	}
	return &catalog{d: d}
}

func (c *catalog) Titles() []Title {
	if s := c.get(); s != nil {
		return s.titles
	}
	return nil
}

// titlesAt is the list with its build time; fresh waits for a rebuild past catalogTTL.
func (c *catalog) titlesAt(fresh bool) ([]Title, time.Time) {
	s := c.get()
	if s == nil {
		return nil, time.Time{}
	}
	if fresh && c.d.Now().Sub(s.built) >= catalogTTL {
		if n := c.rebuild(s.built); n != nil {
			s = n
		}
	}
	return s.titles, s.built
}

func (c *catalog) Lookup(fusePath string) (Title, bool) {
	s, i, ok := c.find(fusePath)
	if !ok {
		return Title{}, false
	}
	return s.titles[i], true
}

func (c *catalog) StubPath(fusePath string) (string, bool) {
	s, _, ok := c.find(fusePath)
	if !ok {
		return "", false
	}
	return s.stubs[fusePath], true
}

// find rebuilds on a miss, so a title added since the last build plays at once.
func (c *catalog) find(p string) (*snapshot, int, bool) {
	s := c.get()
	if s == nil {
		return nil, 0, false
	}
	if i, ok := s.byPath[p]; ok {
		return s, i, true
	}
	if c.d.Now().Sub(s.built) < missRefresh {
		return nil, 0, false
	}
	if s = c.rebuild(s.built); s == nil {
		return nil, 0, false
	}
	i, ok := s.byPath[p]
	return s, i, ok
}

func (c *catalog) get() *snapshot {
	now := c.d.Now()
	c.mu.Lock()
	s := c.snap
	retry := c.errAt.IsZero() || now.Sub(c.errAt) >= errRetry
	if s != nil {
		if now.Sub(s.built) >= catalogTTL && !c.refreshing && retry {
			c.refreshing = true
			c.bg.Add(1)
			go func() {
				defer c.bg.Done()
				c.rebuild(s.built)
				c.mu.Lock()
				c.refreshing = false
				c.mu.Unlock()
			}()
		}
		c.mu.Unlock()
		return s
	}
	c.mu.Unlock()
	if !retry {
		return nil
	}
	return c.rebuild(time.Time{})
}

// wait is for tests: it returns once the background rebuild, if any, has finished.
func (c *catalog) wait() { c.bg.Wait() }

// rebuild builds unless one began after `after`, one succeeded within missRefresh or one
// failed within errRetry: callers queued on buildMu share the build that ran before them.
// A failure keeps the previous snapshot.
func (c *catalog) rebuild(after time.Time) *snapshot {
	c.buildMu.Lock()
	defer c.buildMu.Unlock()
	began := c.d.Now()
	c.mu.Lock()
	s := c.snap
	fresh := s != nil && (s.built.After(after) || began.Sub(s.built) < missRefresh)
	failed := !c.errAt.IsZero() && began.Sub(c.errAt) < errRetry
	c.mu.Unlock()
	if fresh || failed {
		return s
	}
	s, err := c.build(began)
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		c.d.Logf("[Player] WARNING: title list: %v", err)
		c.errAt = c.d.Now()
		return c.snap
	}
	c.snap, c.errAt = s, time.Time{}
	return s
}

func (c *catalog) build(began time.Time) (*snapshot, error) {
	if c.d.List == nil {
		return nil, fmt.Errorf("no library")
	}
	movies, err := c.d.List("movie")
	if err != nil {
		return nil, fmt.Errorf("movies: %w", err)
	}
	eps, err := c.d.List("tv")
	if err != nil {
		return nil, fmt.Errorf("tv: %w", err)
	}
	dead := map[string]bool{}
	if c.d.Failures != nil {
		fs, err := c.d.Failures()
		if err != nil {
			return nil, fmt.Errorf("metadata failures: %w", err)
		}
		for _, f := range fs {
			if libraryview.IsDead(f) {
				dead[strings.ToLower(f.Hash)] = true
			}
		}
	}
	rowIMDB := map[string]string{} // by stub path
	if c.d.Episodes != nil {
		rows, err := c.d.Episodes()
		if err != nil {
			return nil, fmt.Errorf("episodes: %w", err)
		}
		for _, r := range rows {
			if r.ShowIMDB != "" {
				rowIMDB[r.FilePath] = r.ShowIMDB
			}
		}
	}
	// Older rows lack show_imdb: an episode takes it from another one in the same show folder.
	folderIMDB := map[string]string{}
	for _, it := range eps {
		key, _, _ := libraryview.ShowOf(it.FusePath)
		if id := rowIMDB[it.Path]; id != "" && folderIMDB[key] == "" {
			folderIMDB[key] = id
		}
	}

	s := &snapshot{built: began, titles: make([]Title, 0, len(movies)+len(eps)),
		stubs: make(map[string]string, len(movies)+len(eps))}
	add := func(it library.Item, t Title) {
		t.Path, t.Size, t.AddedNS = it.FusePath, it.Size, libraryview.MtimeNS(it.Path)
		t.Ready = !dead[strings.ToLower(it.Hash)]
		s.titles = append(s.titles, t)
		s.stubs[it.FusePath] = it.Path
	}
	for _, it := range movies {
		add(it, Title{Kind: "movie", IMDB: it.IMDB, Year: libraryview.FilmYear(filepath.Base(it.Path))})
	}
	// Episode stubs carry no id of their own (tv_go.go createMKV): the show's is show_imdb.
	for _, it := range eps {
		key, name, year := libraryview.ShowOf(it.FusePath)
		id := rowIMDB[it.Path]
		if id == "" {
			id = folderIMDB[key]
		}
		add(it, Title{Kind: "episode", Show: name, ShowIMDB: id, Year: year,
			Season: libraryview.SeasonOf(it.FusePath, it.Season), Episode: it.Episode})
	}
	sort.Slice(s.titles, func(i, j int) bool {
		a, b := s.titles[i], s.titles[j]
		if a.AddedNS != b.AddedNS {
			return a.AddedNS > b.AddedNS
		}
		return a.Path < b.Path
	})
	s.byPath = make(map[string]int, len(s.titles))
	for i, t := range s.titles {
		s.byPath[t.Path] = i
	}
	return s, nil
}
