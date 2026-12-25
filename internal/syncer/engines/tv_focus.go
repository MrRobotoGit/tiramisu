package engines

import (
	"context"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"tiramisu/internal/library"
	"tiramisu/internal/metadb"
)

// focusTimeout bounds one search started from the Library page, outside the scheduler.
const focusTimeout = 30 * time.Minute

// FocusRequest asks the TV engine to search one show now, as the full sync would, but only
// that show and only those seasons.
type FocusRequest struct {
	Key  string // the show's folder: requests for the same show merge while they wait
	Name string // for the log
	// Entries identify the show: its episode paths and hashes (and IMDb id when known).
	Entries []metadb.EpisodeEntry
	Seasons []int // empty: every season the entries hold
	// Replace treats the show's episodes as absent and their releases as excluded, the way the
	// reaper treats a dead pack: each episode is swapped only when a new release lands, so a
	// search that finds nothing leaves the show as it was.
	Replace bool
	// Held, when set, names a library master holding the TV sync: the request is dropped.
	Held func() string
}

// Focus queues the request and starts it now when no TV sync is running; otherwise the run in
// progress takes it on its way out. started reports which.
func (s *TVSyncer) Focus(req FocusRequest) (started bool) {
	e := s.engine
	e.enqueueFocus(req)
	if e.kickFocus() {
		return true
	}
	e.logger.Printf("[TVFocus] %s queued behind the running TV sync", req.Name)
	return false
}

// enqueueFocus adds req, merged into a waiting request for the same show.
func (e *TVGoEngine) enqueueFocus(req FocusRequest) {
	e.focusMu.Lock()
	defer e.focusMu.Unlock()
	for i := range e.focusQueue {
		q := &e.focusQueue[i]
		if req.Key == "" || q.Key != req.Key {
			continue
		}
		if len(q.Seasons) == 0 || len(req.Seasons) == 0 {
			q.Seasons = nil // every season
		} else {
			for _, s := range req.Seasons {
				if !slices.Contains(q.Seasons, s) {
					q.Seasons = append(q.Seasons, s)
				}
			}
			sort.Ints(q.Seasons)
		}
		q.Replace = q.Replace || req.Replace
		if len(req.Entries) > len(q.Entries) {
			q.Entries = req.Entries
		}
		return
	}
	e.focusQueue = append(e.focusQueue, req)
}

func (e *TVGoEngine) focusPending() bool {
	e.focusMu.Lock()
	defer e.focusMu.Unlock()
	return len(e.focusQueue) > 0
}

// kickFocus starts a drainer when requests wait and the engine is free; false when it is busy
// (its holder drains on the way out) or there is nothing to do.
func (e *TVGoEngine) kickFocus() bool {
	if e.runWaiting.Load() || !e.focusPending() || !e.runMu.TryLock() {
		return false // a waiting Run takes the engine and drains on its way out
	}
	go e.drainAndRelease()
	return true
}

// drainAndRelease runs the queue and releases runMu, re-taking it when a request arrived in the
// window between the last check and the unlock: no request is left without a drainer.
func (e *TVGoEngine) drainAndRelease() {
	for {
		e.drainFocus()
		e.runMu.Unlock()
		// A Run waiting for the engine takes it next and drains the rest on its way out.
		if e.runWaiting.Load() || !e.focusPending() || !e.runMu.TryLock() {
			return
		}
	}
}

// drainFocus runs the queued requests, each on its own deadline; the caller holds runMu.
func (e *TVGoEngine) drainFocus() {
	for {
		e.focusMu.Lock()
		if len(e.focusQueue) == 0 {
			e.focusMu.Unlock()
			return
		}
		req := e.focusQueue[0]
		e.focusQueue = e.focusQueue[1:]
		e.focusMu.Unlock()
		if req.Held != nil {
			if master := req.Held(); master != "" {
				e.logger.Printf("[TVFocus] %s dropped: %s sends this node its library", req.Name, master)
				continue
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), focusTimeout)
		e.focusRun(ctx, req)
		cancel()
	}
}

// focusRun is runFocus, replaceable in tests.
func (e *TVGoEngine) focusRun(ctx context.Context, req FocusRequest) {
	if e.focusHook != nil {
		e.focusHook(ctx, req)
		return
	}
	e.runFocus(ctx, req)
}

// runFocus searches one show; the caller holds runMu.
func (e *TVGoEngine) runFocus(ctx context.Context, req FocusRequest) {
	t0 := time.Now()
	e.processedThisRun = make(map[string]bool)
	e.otherShows = nil
	e.stats = TVSyncStats{}
	e.deadEpisodeKeys = make(map[string]bool)
	e.deadPackHashes = make(map[string]bool)
	e.reloadBlacklist()
	if err := e.prepareRegistry(); err != nil {
		e.logger.Printf("[TVFocus] %s: %v", req.Name, err)
		return
	}

	seasons := req.Seasons
	if len(seasons) == 0 {
		seasons = entrySeasons(req.Entries)
	}
	if len(seasons) == 0 {
		e.logger.Printf("[TVFocus] %s: no season to search", req.Name)
		return
	}
	entries := e.focusEntries(req.Entries)
	show, _, err := e.resolveShow(ctx, entries)
	if err != nil {
		e.logger.Printf("[TVFocus] %s: cannot resolve the show (%v)", req.Name, err)
		return
	}
	if req.Replace {
		for _, en := range entries {
			if en.EpisodeKey != "" {
				e.deadEpisodeKeys[en.EpisodeKey] = true
			}
			if en.Hash != "" {
				e.deadPackHashes[strings.ToLower(en.Hash)] = true
			}
		}
	}
	// One season at a time: processShow searches the whole span between its lowest and
	// highest season, and the seasons asked for are the only ones meant.
	e.logger.Printf("[TVFocus] %s: searching seasons %v (replace %v)", req.Name, seasons, req.Replace)
	for _, s := range seasons {
		if ctx.Err() != nil {
			break
		}
		if req.Held != nil && req.Held() != "" {
			e.logger.Printf("[TVFocus] %s: stopped, a library master holds the TV sync", req.Name)
			break
		}
		e.processShow(ctx, show, s)
	}
	e.logger.Printf("[TVFocus] %s: %d episodes written (%d of them upgrades) in %s", req.Name,
		e.stats.EpisodesCreated, e.stats.Upgrades, time.Since(t0).Round(time.Second))
	if e.stats.EpisodesCreated > 0 {
		if err := e.mediasrv.RefreshLibrary(context.Background(), e.plexTVLib); err != nil {
			e.logger.Printf("[TVFocus] media server refresh failed: %v", err)
		}
	}
}

// focusEntries fills in what the request's paths lack from the registry and the database: the
// episode key and the stored show id, which keeps resolveShow's identity check meaningful (a
// name search alone could pick another show and write its id onto every episode).
func (e *TVGoEngine) focusEntries(in []metadb.EpisodeEntry) []metadb.EpisodeEntry {
	byPath := make(map[string]string, len(e.registry))
	for key, en := range e.registry {
		byPath[en.FilePath] = key
	}
	out := append([]metadb.EpisodeEntry(nil), in...)
	for i := range out {
		if out[i].EpisodeKey == "" {
			out[i].EpisodeKey = byPath[out[i].FilePath]
		}
		if out[i].ShowIMDB == "" && out[i].EpisodeKey != "" && e.db != nil {
			if row, ok, err := e.db.GetEpisode(out[i].EpisodeKey); err == nil && ok {
				out[i].ShowIMDB = row.ShowIMDB
			}
		}
	}
	return out
}

// entrySeasons lists the seasons the entries' file names carry.
func entrySeasons(entries []metadb.EpisodeEntry) []int {
	seen := map[int]bool{}
	for _, en := range entries {
		if s, _ := library.ParseSeasonEpisode(filepath.Base(en.FilePath)); s > 0 {
			seen[s] = true
		}
	}
	out := make([]int, 0, len(seen))
	for s := range seen {
		out = append(out, s)
	}
	sort.Ints(out)
	return out
}
