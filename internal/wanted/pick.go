package wanted

import (
	"context"
	"slices"

	"tiramisu/internal/catalog/fetchcache"
	"tiramisu/internal/library"
	"tiramisu/internal/releases"
	"tiramisu/internal/syncer/engines"
)

// picks is what one search has tried so far.
type picks struct {
	s      *Service
	cfg    engines.SearchConfig
	hashes map[string]bool
	broken map[string]bool // links that gave no hash, in the whole request
}

// resolve completes a picked candidate with its hash; false when there is nothing to try.
func (p *picks) resolve(ctx context.Context, c *engines.Candidate) (engines.Resolved, bool) {
	if p.hashes[c.Hash] || c.Hash == "" && p.broken[c.DownloadURL] {
		return engines.Resolved{}, false
	}
	r, ok := p.s.d.Source.Resolve(ctx, p.cfg, *c)
	if !ok {
		p.broken[c.DownloadURL] = true
		return engines.Resolved{}, false
	}
	if p.hashes[r.Hash] {
		return engines.Resolved{}, false
	}
	p.hashes[r.Hash] = true
	c.Hash = r.Hash
	return r, true
}

// movie files the best candidate that turns out to be the film, and alive.
func (s *Service) movie(ctx context.Context, cfg engines.SearchConfig, j *job, t Title) {
	m, err := s.d.Source.Movie(ctx, cfg, t.TMDBID, t.IMDB)
	if err != nil {
		s.logf("movie %q: %v", t.Name, err)
		return
	}
	if !s.claim(j, m.TMDBID, m.IMDB) || s.hasMovie(m) {
		return
	}
	// The settings are read now: the job may have waited in the queue.
	live := s.d.Config()
	if !s.d.Source.HomeReleaseAllowed(ctx, cfg, live.MovieRequireHomeRelease, m) {
		s.logf("%s (%d): not searched, no digital or physical release confirmed yet", m.Title, m.Year)
		return
	}
	res, err := s.d.Source.SearchMovie(fetchcache.With(ctx), cfg, m.IMDB, m.Title, m.Year)
	if err != nil {
		s.logf("%s (%d): search failed: %v", m.Title, m.Year, err)
		return
	}
	checks := s.d.Source.MovieChecks(cfg, live.MovieReleaseTitleCheck, live.MovieFilenameCheck, m)
	target := releases.Target{Type: "movie", IMDB: m.IMDB, Title: m.Title, Year: m.Year}
	p, tried := &picks{s, cfg, map[string]bool{}, map[string]bool{}}, 0
	for _, c := range res.Candidates {
		if ctx.Err() != nil {
			break
		}
		if !checks.Release(ctx, c) {
			continue
		}
		link, ok := p.resolve(ctx, &c)
		if !ok {
			continue
		}
		// Search and metadata take minutes: a sync may have filed the film meanwhile.
		if s.hasMovie(m) {
			return
		}
		tried++
		req := releases.Request(target, res, c)
		req.Magnet, req.TorrentFile, req.MissingOnly = link.Magnet, link.File, true
		req.SelectFiles = func(files []library.FileStat) ([]library.FileStat, error) { return checks.Files(ctx, c, files) }
		_, err := s.d.Library.Add(ctx, req)
		if err == nil {
			s.logf("%s (%d): added %s", m.Title, m.Year, c.Name)
			return
		}
		s.logf("%s (%d): %s failed: %v", m.Title, m.Year, c.Name, err)
		if hopeless(err) {
			return
		}
	}
	s.logf("%s (%d): nothing added, %d candidates, %d tried, search complete=%v", m.Title, m.Year, len(res.Candidates), tried, res.Complete)
}

// hasMovie also answers true when the library cannot be read: an add would be blind.
func (s *Service) hasMovie(m releases.Movie) bool {
	has, err := s.d.Library.HasMovie(m.IMDB, m.Title, m.Year)
	if err != nil {
		s.logf("%s (%d): cannot read the library: %v", m.Title, m.Year, err)
		return true
	}
	if has {
		s.logf("%s (%d): already in the library", m.Title, m.Year)
	}
	return has
}

// show files every aired season, each searched on its own: one season failing must not stop
// the others.
func (s *Service) show(ctx context.Context, cfg engines.SearchConfig, j *job, t Title) {
	sh, err := s.d.Source.Show(ctx, cfg, t.TMDBID, t.IMDB)
	if err != nil {
		s.logf("show %q: %v", t.Name, err)
		return
	}
	if !s.claim(j, sh.TMDBID, sh.IMDB) {
		return
	}
	var seasons []int
	for n, last := range sh.Aired {
		if last == 0 {
			continue
		}
		// All of them before the first add: another show of the same name stops the request.
		left, err := s.missing(sh, n)
		if err != nil {
			s.logf("%s (%s): nothing added: %v", sh.Name, sh.IMDB, err)
			return
		}
		if len(left) > 0 {
			seasons = append(seasons, n)
		}
	}
	slices.Sort(seasons)
	s.logf("%s: seasons with missing episodes: %v", sh.Name, seasons)
	broken := map[string]bool{}
	for _, n := range seasons {
		if ctx.Err() != nil {
			s.logf("%s: stopped before season %d: %v", sh.Name, n, ctx.Err())
			return
		}
		if !s.season(ctx, cfg, sh, n, broken) {
			return
		}
	}
}

// missing lists the aired episodes of season the library lacks.
func (s *Service) missing(sh releases.Show, season int) (map[int]bool, error) {
	out := map[int]bool{}
	for ep := 1; ep <= sh.Aired[season]; ep++ {
		has, err := s.d.Library.HasEpisode(sh.Name, sh.FirstAirDate, sh.IMDB, season, ep)
		if err != nil {
			return nil, err
		}
		if !has {
			out[ep] = true
		}
	}
	return out, nil
}

// season follows the TV sync's order: packs first, best first, until every aired episode is
// there, then single episodes for the ones left. False when the whole show must stop.
func (s *Service) season(ctx context.Context, cfg engines.SearchConfig, sh releases.Show, season int, broken map[string]bool) bool {
	left, err := s.missing(sh, season) // a pack of an earlier season may have filed this one
	if err != nil {
		s.logf("%s S%02d: cannot read the library: %v", sh.Name, season, err)
		return false
	}
	if len(left) == 0 {
		return true
	}
	res, err := s.d.Source.SearchShow(fetchcache.With(ctx), cfg, sh.IMDB, sh.TMDBID, season)
	if err != nil {
		s.logf("%s S%02d: search failed: %v", sh.Name, season, err)
		return true
	}
	checks := s.d.Source.EpisodeChecks(cfg, sh, res.KnownTitles)
	p := &picks{s, cfg, map[string]bool{}, broken}
	// try reports whether the show can go on.
	try := func(c engines.Candidate) bool {
		link, ok := p.resolve(ctx, &c)
		if !ok {
			return true
		}
		req := releases.Request(releases.Target{Type: "tv"}, res, c)
		req.Magnet, req.TorrentFile, req.MissingOnly, req.ShowIMDB = link.Magnet, link.File, true, sh.IMDB
		req.SelectFiles = func(files []library.FileStat) ([]library.FileStat, error) { return checks.Files(ctx, c, files) }
		if _, err := s.d.Library.Add(ctx, req); err != nil {
			s.logf("%s S%02d: %s failed: %v", sh.Name, season, c.Name, err)
			return !hopeless(err)
		}
		s.logf("%s S%02d: added %s", sh.Name, season, c.Name)
		// Read back: a pack may hold less than it says.
		if left, err = s.missing(sh, season); err != nil {
			s.logf("%s S%02d: cannot read the library: %v", sh.Name, season, err)
			return false
		}
		return true
	}
	// "Show S01 1080p" is a pack the profile does not recognise, or a special: after the packs.
	for _, fullpack := range []bool{true, false} {
		for _, c := range res.Candidates {
			if len(left) == 0 || ctx.Err() != nil {
				break
			}
			if c.Season == season && c.Episode == 0 && c.Fullpack == fullpack && !try(c) {
				return false
			}
		}
	}
	for _, c := range res.Candidates {
		if ctx.Err() != nil {
			break
		}
		if c.Season == season && left[c.Episode] && !try(c) {
			return false
		}
	}
	if len(left) > 0 {
		s.logf("%s S%02d: %d of %d episodes not found, %d candidates, search complete=%v",
			sh.Name, season, len(left), sh.Aired[season], len(res.Candidates), res.Complete)
	}
	return true
}
