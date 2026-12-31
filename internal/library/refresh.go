package library

import (
	"context"
	"time"
)

const defaultRefreshDelay = 15 * time.Second

// refreshRequestTimeout bounds each media-server request; a failed targeted update
// gets its own full-scan attempt with a fresh timeout.
var refreshRequestTimeout = 30 * time.Second

// MediaServer is the Plex/Jellyfin library refresh. mediaserver.Client implements it.
type MediaServer interface {
	RefreshLibrary(ctx context.Context, sectionID int) error
}

// PathRefresher is implemented by media servers that can scan specific paths instead of the whole library.
type PathRefresher interface {
	UpdatePaths(ctx context.Context, paths []string) error
}

// ChangeNotifier is a PathRefresher that can also be told of removed paths.
type ChangeNotifier interface {
	UpdateChanges(ctx context.Context, created, removed []string) error
}

type refreshState struct {
	running bool
	full    bool
	paths   map[string]bool // true when created, false when removed
	queued  bool
}

func mediaPaths(files []AddedFile) []string {
	paths := make([]string, 0, len(files))
	for _, file := range files {
		if file.FusePath != "" {
			paths = append(paths, file.FusePath)
		}
	}
	return paths
}

// refreshAudio targets the section's whole library folder, never one album: for an artist it
// knows, Jellyfin finds the albums by tag and would skip a folder it has not read yet.
func (m *Manager) refreshAudio(section Section) {
	m.scheduleRefresh(m.audioSection(section), string(section))
}

// scheduleRefresh targets the added paths when supported; without any it asks for a full scan.
func (m *Manager) scheduleRefresh(section int, paths ...string) {
	m.scheduleChanges(section, paths, nil)
}

// scheduleChanges coalesces a burst of changes per section. For one path the last state wins.
func (m *Manager) scheduleChanges(section int, created, removed []string) {
	if m.cfg.MediaServer == nil {
		return
	}
	delay := m.cfg.RefreshDelay
	if delay <= 0 {
		delay = defaultRefreshDelay
	}
	clean := 0
	m.mu.Lock()
	if m.refreshes == nil {
		m.refreshes = map[int]*refreshState{}
	}
	state := m.refreshes[section]
	if state == nil {
		state = &refreshState{paths: map[string]bool{}}
		m.refreshes[section] = state
	}
	for _, p := range removed {
		if p != "" {
			state.paths[p] = false
			clean++
		}
	}
	for _, p := range created {
		if p != "" {
			state.paths[p] = true
			clean++
		}
	}
	if clean == 0 {
		state.full = true
	}
	if state.running {
		state.queued = true
		m.mu.Unlock()
		return
	}
	state.running = true
	m.mu.Unlock()
	go m.runRefresh(section, state, delay)
}

func (m *Manager) runRefresh(section int, state *refreshState, delay time.Duration) {
	for {
		time.Sleep(delay)
		m.mu.Lock()
		var created, removed []string
		for p, isNew := range state.paths {
			if isNew {
				created = append(created, p)
			} else {
				removed = append(removed, p)
			}
		}
		state.paths = map[string]bool{}
		full := state.full
		state.full = false
		state.queued = false
		m.mu.Unlock()

		err := m.applyRefresh(section, created, removed, full)
		if err != nil {
			m.cfg.Logger.Printf("[LibraryAPI] WARNING: library refresh failed: %v", err)
		}

		m.mu.Lock()
		if err != nil && !state.queued {
			// These changes reached nobody: the next request scans everything.
			state.full, state.running = true, false
			m.mu.Unlock()
			return
		}
		state.full = state.full || err != nil
		if !state.queued && len(state.paths) == 0 && !state.full {
			delete(m.refreshes, section)
			m.mu.Unlock()
			return
		}
		state.queued = false
		m.mu.Unlock()
	}
}

// pathUpdate is the targeted update for these changes, nil when the server has none.
func (m *Manager) pathUpdate(created, removed []string) func(context.Context) error {
	if len(removed) > 0 {
		if n, ok := m.cfg.MediaServer.(ChangeNotifier); ok {
			return func(ctx context.Context) error { return n.UpdateChanges(ctx, created, removed) }
		}
		return nil
	}
	if r, ok := m.cfg.MediaServer.(PathRefresher); ok && len(created) > 0 {
		return func(ctx context.Context) error { return r.UpdatePaths(ctx, created) }
	}
	return nil
}

func (m *Manager) applyRefresh(section int, created, removed []string, full bool) error {
	if !full {
		if update := m.pathUpdate(created, removed); update != nil {
			ctx, cancel := context.WithTimeout(context.Background(), refreshRequestTimeout)
			err := update(ctx)
			cancel()
			if err == nil {
				m.cfg.Logger.Printf("[LibraryAPI] Media paths updated: %d path(s)", len(created)+len(removed))
				return nil
			}
			m.cfg.Logger.Printf("[LibraryAPI] WARNING: targeted refresh failed: %v; falling back to full scan", err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), refreshRequestTimeout)
	defer cancel()
	return m.cfg.MediaServer.RefreshLibrary(ctx, section)
}
