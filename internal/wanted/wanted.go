// Package wanted files the titles a paired app asks for: it searches, picks and adds on its
// own, after the request that asked is gone.
package wanted

import (
	"context"
	"errors"
	"log"
	"net/http"
	"runtime/debug"
	"sync"
	"time"

	"tiramisu/internal/config"
	"tiramisu/internal/library"
	"tiramisu/internal/releases"
	"tiramisu/internal/syncer/engines"
)

// Title is what the app asks for: at least one id. Name and Year are the app's own, for the log.
type Title struct {
	Type   string // movie or tv
	TMDBID int
	IMDB   string
	Name   string
	Year   int
}

// ErrUnavailable: no TMDB key, or the engine is stopping.
var ErrUnavailable = errors.New("requests are unavailable")

// Library is the part of *library.Manager the service uses.
type Library interface {
	Add(ctx context.Context, req library.AddRequest) (*library.AddResponse, error)
	LocalChange(kind string, add bool) error
	HasMovie(imdb, title string, year int) (bool, error)
	HasEpisode(show, firstAirDate, showIMDB string, season, episode int) (bool, error)
}

// Source is the network side; releases.Source implements it.
type Source interface {
	Movie(ctx context.Context, cfg engines.SearchConfig, tmdbID int, imdb string) (releases.Movie, error)
	Show(ctx context.Context, cfg engines.SearchConfig, tmdbID int, imdb string) (releases.Show, error)
	HomeReleaseAllowed(ctx context.Context, cfg engines.SearchConfig, required bool, m releases.Movie) bool
	SearchMovie(ctx context.Context, cfg engines.SearchConfig, imdb, title string, year int) (engines.SearchResult, error)
	SearchShow(ctx context.Context, cfg engines.SearchConfig, imdb string, tmdbID int, seasons ...int) (engines.SearchResult, error)
	Resolve(ctx context.Context, cfg engines.SearchConfig, c engines.Candidate) (engines.Resolved, bool)
	MovieChecks(cfg engines.SearchConfig, releaseMode, fileMode string, m releases.Movie) releases.MovieChecks
	EpisodeChecks(cfg engines.SearchConfig, sh releases.Show, known []string) releases.EpisodeChecks
}

type Deps struct {
	Library Library
	Source  Source // nil = releases.Source
	Config  func() *config.Config
	Logger  *log.Logger
}

const closeWait = 5 * time.Second

type job struct {
	title   Title
	yielded bool // another job turned out to be the same title
}

// Service works on the titles asked for, one film and one show at a time: a show can take
// hours and must not hold the films back.
type Service struct {
	d      Deps
	ctx    context.Context
	cancel context.CancelFunc
	films  chan struct{}
	shows  chan struct{}
	wg     sync.WaitGroup

	mu     sync.Mutex
	jobs   []*job
	closed bool
	leave  time.Time // when Wait gives up
}

func New(d Deps) *Service {
	if d.Source == nil {
		d.Source = releases.Source{}
	}
	if d.Logger == nil {
		d.Logger = log.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Service{d: d, ctx: ctx, cancel: cancel, films: make(chan struct{}, 1), shows: make(chan struct{}, 1)}
}

// Request takes t in charge and returns at once; a title already being worked on is not
// started twice. The error is library.ErrLibraryFromMaster or ErrUnavailable.
func (s *Service) Request(t Title) error {
	if err := s.d.Library.LocalChange(t.Type, true); err != nil {
		return err
	}
	if s.d.Config().TMDBAPIKey == "" {
		return ErrUnavailable
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrUnavailable
	}
	for _, j := range s.jobs {
		if !j.yielded && same(j.title, t) {
			return nil
		}
	}
	j := &job{title: t}
	s.jobs = append(s.jobs, j)
	s.wg.Add(1)
	go s.run(j)
	return nil
}

func same(a, b Title) bool {
	return a.Type == b.Type && (a.TMDBID != 0 && a.TMDBID == b.TMDBID || a.IMDB != "" && a.IMDB == b.IMDB)
}

// claim records both ids of j's title. False when another job has the same title: it was
// asked for by the other id, and that job goes on alone.
func (s *Service) claim(j *job, tmdbID int, imdb string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	j.title.TMDBID, j.title.IMDB = tmdbID, imdb
	for _, o := range s.jobs {
		if o != j && !o.yielded && same(o.title, j.title) {
			j.yielded = true
			return false
		}
	}
	return true
}

func (s *Service) run(j *job) {
	defer s.wg.Done()
	defer func() {
		if r := recover(); r != nil {
			s.logf("%s panicked: %v\n%s", j.title.Type, r, debug.Stack())
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		for i, o := range s.jobs {
			if o == j {
				s.jobs = append(s.jobs[:i], s.jobs[i+1:]...)
				break
			}
		}
	}()
	slot := s.shows
	if j.title.Type == "movie" {
		slot = s.films
	}
	select {
	case slot <- struct{}{}:
		defer func() { <-slot }()
	case <-s.ctx.Done():
		return
	}
	if s.ctx.Err() != nil {
		return
	}
	t := j.title
	// An explicit request is not filtered by the blacklist.
	cfg := releases.SearchConfig(s.d.Config(), nil, s.d.Logger)
	cfg.KeepUnresolved = true // a link is fetched only for the release about to be tried
	s.logf("%s %q (%d) tmdb=%d imdb=%s: started", t.Type, t.Name, t.Year, t.TMDBID, t.IMDB)
	if t.Type == "movie" {
		s.movie(s.ctx, cfg, j, t)
	} else {
		s.show(s.ctx, cfg, j, t)
	}
}

// Stop refuses new titles and cancels the work in progress, without waiting for it.
func (s *Service) Stop() {
	s.mu.Lock()
	if !s.closed {
		s.closed, s.leave = true, time.Now().Add(closeWait)
	}
	s.mu.Unlock()
	s.cancel()
}

// Wait gives the work stopped by Stop until closeWait after it to undo a half-made add.
func (s *Service) Wait() {
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	s.mu.Lock()
	left := time.Until(s.leave)
	s.mu.Unlock()
	select {
	case <-done:
	case <-time.After(left):
		s.logf("still busy, leaving")
	}
}

func (s *Service) logf(format string, args ...any) { s.d.Logger.Printf("[Wanted] "+format, args...) }

// hopeless reports an add error every other candidate would meet too.
func hopeless(err error) bool {
	if errors.Is(err, library.ErrLibraryFromMaster) || errors.Is(err, library.ErrOtherShow) || errors.Is(err, library.ErrInLibrary) {
		return true
	}
	var le *library.Error
	return errors.As(err, &le) && (le.Status == http.StatusInternalServerError || le.Status == http.StatusServiceUnavailable)
}
