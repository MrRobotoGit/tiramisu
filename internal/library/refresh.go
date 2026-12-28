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

type refreshState struct {
	running bool
	full    bool
	paths   map[string]bool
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

// scheduleRefresh coalesces a burst of adds per section and targets added paths when supported.
func (m *Manager) scheduleRefresh(section int, paths ...string) {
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
	for _, p := range paths {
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
		paths := make([]string, 0, len(state.paths))
		for p := range state.paths {
			paths = append(paths, p)
		}
		state.paths = map[string]bool{}
		full := state.full
		state.full = false
		state.queued = false
		m.mu.Unlock()

		if err := m.applyRefresh(section, paths, full); err != nil {
			m.cfg.Logger.Printf("[LibraryAPI] WARNING: library refresh failed: %v", err)
		}

		m.mu.Lock()
		if !state.queued && len(state.paths) == 0 && !state.full {
			delete(m.refreshes, section)
			m.mu.Unlock()
			return
		}
		state.queued = false
		m.mu.Unlock()
	}
}

func (m *Manager) applyRefresh(section int, paths []string, full bool) error {
	if !full && len(paths) > 0 {
		if refresher, ok := m.cfg.MediaServer.(PathRefresher); ok {
			ctx, cancel := context.WithTimeout(context.Background(), refreshRequestTimeout)
			err := refresher.UpdatePaths(ctx, paths)
			cancel()
			if err == nil {
				m.cfg.Logger.Printf("[LibraryAPI] Media paths updated: %d path(s)", len(paths))
				return nil
			}
			m.cfg.Logger.Printf("[LibraryAPI] WARNING: targeted refresh failed: %v; falling back to full scan", err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), refreshRequestTimeout)
	defer cancel()
	return m.cfg.MediaServer.RefreshLibrary(ctx, section)
}
